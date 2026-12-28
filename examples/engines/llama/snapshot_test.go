package llama_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/snapshot"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/snapshot/replay"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// The snapshot harness (R7). testdata/snapshots holds anonymized plan
// snapshots (package snapshot). For each:
//
//   - TestSnapshotReplayReproducesPlans: the Go placement re-run offline
//     (package replay) must give the recorded plan, field by field (choice
//     below). This proves the snapshot holds every input the plan used; a
//     difference names the snapshot's missing inputs.
//   - TestSnapshotFleetPlaceMatchesGo: for every forced or simple automatic
//     kind: llama plan, a kind: script profile that asks fleet.place for the
//     same need, planned against the same replayed facts, must get the Go
//     plan's nodes, in order, with its budgets (or its refusal).
//
// The committed snapshots are synthetic (built from fixtures below and
// recorded through the recorder, so anonymized by the tool); a recording
// of a live fleet goes in the same folder.

var updateSnapshots = flag.Bool("update-snapshots", false, "rewrite testdata/snapshots/synthetic-*.json from the fixtures")

const snapDir = "testdata/snapshots"

func readSnapshots(t *testing.T) map[string]*snapshot.Snapshot {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(snapDir, "*.json"))
	out := map[string]*snapshot.Snapshot{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if found, err := snapshot.Check(b, nil); err != nil || len(found) > 0 {
			t.Fatalf("%s is not clean: %v %v", f, err, found)
		}
		s, err := snapshot.Parse(b)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out[filepath.Base(f)] = s
	}
	if len(out) == 0 {
		t.Fatalf("no snapshots in %s", snapDir)
	}
	return out
}

// choice is what a plan decided, the fields the self-check compares.
type choice struct {
	Action      string
	Nodes       []string
	Budgets     []int
	Shares      []float64
	Victims     []string
	Host        string
	HostNode    string
	NeedMiB     int
	FitNeedMiB  int
	Measured    bool
	RequiredMiB int
	CapacityMiB int
	Reason      string
	Memory      []memRow
}

type memRow struct {
	ID                                                  string
	WillTake, Weights, Context, Fill, Available, Margin int
	Remains                                             int
}

func choiceOf(p map[string]any) choice {
	num := func(m map[string]any, k string) int { f, _ := m[k].(float64); return int(f) }
	str := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	c := choice{Action: str(p, "action"), Host: str(p, "host"), HostNode: str(p, "host_node"), NeedMiB: num(p, "need_mib"),
		FitNeedMiB: num(p, "fit_need_mib"), RequiredMiB: num(p, "required_mib"), CapacityMiB: num(p, "capacity_mib"), Reason: str(p, "reason")}
	c.Measured, _ = p["measured"].(bool)
	pl, _ := p["placement"].([]any)
	for _, e := range pl {
		n, _ := e.(map[string]any)
		c.Nodes = append(c.Nodes, str(n, "id"))
		c.Budgets = append(c.Budgets, num(n, "budget_mib"))
		sh, _ := n["share"].(float64)
		c.Shares = append(c.Shares, float64(int64(sh*1e9+0.5))/1e9)
	}
	vs, _ := p["victims"].([]any)
	for _, e := range vs {
		v, _ := e.(map[string]any)
		c.Victims = append(c.Victims, str(v, "profile"))
	}
	sort.Strings(c.Victims)
	if m, ok := p["memory"].(map[string]any); ok {
		rows, _ := m["nodes"].([]any)
		for _, e := range rows {
			r, _ := e.(map[string]any)
			c.Memory = append(c.Memory, memRow{ID: str(r, "id"), WillTake: num(r, "will_take_mib"), Weights: num(r, "weights_mib"),
				Context: num(r, "context_mib"), Fill: num(r, "fill_reserve_mib"), Available: num(r, "available_mib"),
				Margin: num(r, "margin_mib"), Remains: num(r, "remains_mib")})
		}
		sort.Slice(c.Memory, func(i, j int) bool { return c.Memory[i].ID < c.Memory[j].ID })
	}
	return c
}

// diffChoice names the fields where two choices differ.
func diffChoice(want, got choice) []string {
	var out []string
	wv, gv := reflect.ValueOf(want), reflect.ValueOf(got)
	for i := 0; i < wv.NumField(); i++ {
		if !reflect.DeepEqual(wv.Field(i).Interface(), gv.Field(i).Interface()) {
			out = append(out, fmt.Sprintf("%s: recorded %v, replayed %v", wv.Type().Field(i).Name, wv.Field(i).Interface(), gv.Field(i).Interface()))
		}
	}
	return out
}

func TestSnapshotReplayReproducesPlans(t *testing.T) {
	compared := 0
	for file, s := range readSnapshots(t) {
		if len(s.Busy) > 0 {
			t.Logf("%s: not replayed: profiles %v were busy when recorded (replay of busy fleets is R7.6)", file, s.Busy)
			continue
		}
		env, err := replay.New(s, replay.Options{})
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, name := range sortedKeys(s.Plans) {
			var rec map[string]any
			if err := json.Unmarshal(s.Plans[name], &rec); err != nil {
				t.Fatal(err)
			}
			got, err := env.Plan(name)
			if err != nil {
				t.Errorf("%s %s: %v", file, name, err)
				continue
			}
			if d := diffChoice(choiceOf(rec), choiceOf(got)); len(d) > 0 {
				t.Errorf("%s %s: the replay does not reproduce the recorded plan; the snapshot lacks an input (its missing list: %v):\n  %s",
					file, name, s.Missing, strings.Join(d, "\n  "))
			}
			compared++
		}
		env.Close()
	}
	t.Logf("%d plans replayed", compared)
	if compared == 0 {
		t.Fatal("no plan was compared")
	}
}

// ---- fleet.place against the Go plan ----

var placeLine = regexp.MustCompile(`PLACE ok=(True|False) reason=(\S*) ids=(\S*) budgets=(\S*) victims=(\S*)`)

// placeScript asks fleet.place and fails with a line the test reads.
func placeScript(call string) string {
	return `
def j(xs):
    return ",".join([str(x) for x in xs]) or "-"

def plan(req, fleet):
    p = fleet.place(` + call + `)
    fail("PLACE ok=%s reason=%s ids=%s budgets=%s victims=%s" % (p.ok, p.reason or "-", j([n.id for n in p.nodes]),
        j([n.budget_mib for n in p.nodes]), j(p.victims)))
`
}

func TestSnapshotFleetPlaceMatchesGo(t *testing.T) {
	compared, kinds, skipped := 0, map[string]int{}, map[string]string{}
	for file, s := range readSnapshots(t) {
		if len(s.Busy) > 0 {
			skipped[file] = "busy when recorded (R7.6)"
			continue
		}
		doc, err := config.ParseDocument(s.Config)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }})
		if err != nil {
			t.Fatal(err)
		}
		var cases []placeCase
		for _, name := range sortedKeys(s.Plans) {
			var rec map[string]any
			_ = json.Unmarshal(s.Plans[name], &rec)
			c, skip := placeCaseOf(name, doc, cfg.Defaults, rec)
			if skip != "" {
				skipped[file+"/"+name] = skip
				continue
			}
			cases = append(cases, c)
		}
		env, err := replay.New(s, replay.Options{Edit: func(d *config.Document) {
			for _, c := range cases {
				d.Profiles["place-"+c.profile] = &config.ProfileSpec{Kind: "script", Script: placeScript(c.call)}
			}
		}})
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, c := range cases {
			got, err := env.Plan("place-" + c.profile)
			if err != nil {
				t.Fatalf("%s %s: %v", file, c.profile, err)
			}
			b, _ := json.Marshal(got)
			m := placeLine.FindStringSubmatch(string(b))
			if m == nil {
				t.Fatalf("%s %s: no PLACE line in the script plan: %s", file, c.profile, b)
			}
			script := fmt.Sprintf("ok=%s reason=%s ids=%s budgets=%s", m[1], m[2], m[3], m[4])
			if script != c.want {
				t.Errorf("%s %s (%s): fleet.place(%s)\n  script %s\n  go     %s", file, c.profile, c.kind, c.call, script, c.want)
			}
			compared++
			kinds[c.kind]++
		}
		env.Close()
	}
	t.Logf("%d placements compared: %v", compared, kinds)
	for _, k := range sortedKeys(skipped) {
		t.Logf("skipped %s: %s", k, skipped[k])
	}
	// Pinned: the synthetic snapshots give 13 placements (3 forced, 10
	// automatic) and nothing is skipped. A new snapshot, or a plan that
	// stops being comparable, must change these on purpose. This is a
	// self-consistency check on synthetic snapshots, not a reproduction of
	// recorded live plans, until a live snapshot exists.
	wantSkipped := map[string]string{}
	if compared != 13 || kinds["forced"] != 3 || kinds["automatic"] != 10 || !reflect.DeepEqual(skipped, wantSkipped) {
		t.Fatalf("%d compared (%v), skipped %v: want 13 (3 forced, 10 automatic), skipped %v", compared, kinds, skipped, wantSkipped)
	}
}

type placeCase struct {
	profile, kind, call, want string
}

// placeCaseOf (skip "" when there is one) is the fleet.place call for a kind: llama profile's recorded
// plan, when the plan is a forced or a simple automatic one: the host runs
// on the scheduler's machine or on a node of the placement, no stage
// count was searched, no gate retry. The engine's tuned figures are passed
// as the llama library will pass them (d: max_pool, min_share_mib,
// device_overhead_mib); the fleet's rules are core's. want is the Go
// answer in the PLACE line's terms.
func placeCaseOf(name string, doc *config.Document, d config.Defaults, rec map[string]any) (placeCase, string) {
	spec := doc.Profiles[name]
	if spec == nil {
		return placeCase{}, "no profile spec"
	}
	c := choiceOf(rec)
	var args []string
	need, _ := rec["need_mib"].(float64)
	args = append(args, strconv.Itoa(int(need)))
	if measured, _ := rec["measured"].(bool); !measured {
		return placeCase{}, "an estimated need (R6's facts, R7.1)"
	}
	kind := "automatic"
	args = append(args, fmt.Sprintf("min_share_mib = %d", d.MinShareMiB))
	if len(spec.AllowTiers) > 0 {
		var ts []string
		for _, t := range spec.AllowTiers {
			ts = append(ts, strconv.Itoa(t))
		}
		args = append(args, "tiers = "+starList(ts))
	}
	if len(spec.ForceNodes) > 0 {
		// forced: no fit check, the order given; tiers and min_share
		// still decide which forced nodes are usable
		kind = "forced"
		args = append(args, "nodes = "+starList(spec.ForceNodes))
	} else {
		// a measured need contains the per-node cost: no per_node_mib
		fill := 0
		for _, r := range c.Memory {
			fill = max(fill, r.Fill)
		}
		if fill > 0 {
			args = append(args, fmt.Sprintf("reserve_mib = %d", fill))
		}
		limit := max(d.MaxPool, 1)
		if spec.MaxNodes != nil && *spec.MaxNodes > 0 && *spec.MaxNodes < limit {
			limit = *spec.MaxNodes
		}
		args = append(args, fmt.Sprintf("max_nodes = %d", limit))
	}
	want := ""
	switch {
	case len(c.Nodes) > 0:
		want = fmt.Sprintf("ok=True reason=- ids=%s budgets=%s", joinOr(c.Nodes), joinOr(intsS(c.Budgets)))
	default:
		r := refusalWord(c.Reason)
		if r == "" {
			return placeCase{}, "a refusal fleet.place does not make: " + c.Reason
		}
		want = fmt.Sprintf("ok=False reason=%s ids=- budgets=-", r)
	}
	return placeCase{profile: name, kind: kind, call: strings.Join(args, ", "), want: want}, ""
}

// refusalWord is fleet.place's reason for a Go plan's refusal text.
func refusalWord(reason string) string {
	switch {
	case strings.Contains(reason, "forced nodes unavailable"), strings.Contains(reason, "is not in the fleet view"):
		return "forced_unavailable"
	case strings.Contains(reason, "exceeds"):
		return "exceeds_capacity"
	case strings.Contains(reason, "does not fit"):
		return "no_fit"
	}
	return ""
}

func starList(xs []string) string {
	var q []string
	for _, x := range xs {
		q = append(q, strconv.Quote(x))
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func joinOr(xs []string) string {
	if len(xs) == 0 {
		return "-"
	}
	return strings.Join(xs, ",")
}

func intsS(xs []int) []string {
	var out []string
	for _, x := range xs {
		out = append(out, strconv.Itoa(x))
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- the synthetic snapshots ----

// synthetic is a fleet and configuration built from the fixtures' shapes:
// consoles that share memory, discrete GPUs, the scheduler's machine.
type synthetic struct {
	name  string
	nodes []snapshot.Node
	doc   map[string]any
}

func console(id string, free int) snapshot.Node {
	return snapshot.Node{ID: id, Hostname: id, Addr: "", Online: true, Priority: 1, TotalMiB: 16000, FreeMiB: free, HeadroomMiB: 1000,
		SharedMemory: true, LinkMBs: 11, SettleMS: 3000}
}

func gpu(id string, total, free int) snapshot.Node {
	return snapshot.Node{ID: id, Hostname: id, Online: true, Priority: 2, TotalMiB: total, FreeMiB: free, HeadroomMiB: 200, LinkMBs: 110, SettleMS: 8000}
}

func schedMachine(free int) snapshot.Node {
	return snapshot.Node{ID: "sched-box", Hostname: "sched-box", Local: true, Online: true, Priority: 3, TotalMiB: 8000, FreeMiB: free, HeadroomMiB: 200, SettleMS: 2000}
}

func withAddrs(ns ...snapshot.Node) []snapshot.Node {
	for i := range ns {
		if !ns[i].Local {
			ns[i].Addr = fmt.Sprintf("192.0.2.%d:50052", 20+i)
		}
	}
	return ns
}

func prof(model string, needs int, more map[string]any) map[string]any {
	p := map[string]any{"model": model, "ctx": 4096, "needs_mib": needs}
	for k, v := range more {
		p[k] = v
	}
	return p
}

func synthetics() []synthetic {
	settings := map[string]any{"membership": "fleet"}
	return []synthetic{
		{name: "synthetic-forced", nodes: withAddrs(schedMachine(500), console("console-north", 13600), console("console-south", 13580),
			console("console-east", 12000), gpu("gpu-tower", 8000, 7000)),
			doc: map[string]any{"settings": settings, "profiles": map[string]any{
				"forced-one":     prof("one.gguf", 4000, map[string]any{"force_nodes": []string{"gpu-tower"}}),
				"forced-split":   prof("split.gguf", 9000, map[string]any{"force_nodes": []string{"console-east", "console-north", "gpu-tower"}, "tensor_split": []int{5, 3, 2}}),
				"forced-missing": prof("gone.gguf", 4000, map[string]any{"force_nodes": []string{"console-north", "console-nowhere"}}),
			}}},
		{name: "synthetic-auto", nodes: withAddrs(schedMachine(500), console("console-north", 13600), console("console-south", 13590),
			console("console-east", 12000), console("console-west", 9000), gpu("gpu-tower", 8000, 7000), gpu("gpu-laptop", 8000, 6500)),
			doc: map[string]any{"settings": settings, "profiles": map[string]any{
				"single":   prof("single.gguf", 5000, nil),
				"pair":     prof("pair.gguf", 20000, nil),
				"triple":   prof("triple.gguf", 30000, nil),
				"capped":   prof("capped.gguf", 30000, map[string]any{"max_nodes": 2}),
				"gpus":     prof("gpus.gguf", 9000, map[string]any{"allow_tiers": []int{2}}),
				"consoles": prof("consoles.gguf", 22000, map[string]any{"allow_tiers": []int{1}}),
				"huge":     prof("huge.gguf", 200000, nil),
			}}},
		{name: "synthetic-tolerance", nodes: withAddrs(schedMachine(500), console("console-north", 13600), console("console-south", 13550),
			console("console-east", 13500), gpu("gpu-tower", 12000, 11000)),
			doc: map[string]any{"settings": map[string]any{"membership": "fleet", "placement_tolerance_mib": 256, "margin_measured_mib": 400},
				"profiles": map[string]any{
					"near-equal": prof("near.gguf", 24000, nil),
					"three-way":  prof("three.gguf", 33000, nil),
					"one-gpu":    prof("gpu.gguf", 10000, nil),
				}}},
	}
}

// TestWriteSyntheticSnapshots (with -update-snapshots) records the
// synthetic fleets: each is replayed, its API served on a loopback port,
// and the recorder (the same code as plan-snapshot) records it, so the
// committed files are anonymized by the tool. The fixtures' node facts
// the API does not show are filled in from the fixture, by generic name.
func TestWriteSyntheticSnapshots(t *testing.T) {
	if !*updateSnapshots {
		t.Skip("run with -update-snapshots to rewrite the synthetic snapshots")
	}
	for _, sy := range synthetics() {
		cfgJSON, _ := json.Marshal(sy.doc)
		seed := &snapshot.Snapshot{Format: snapshot.Format, Config: cfgJSON, Nodes: sy.nodes, Plans: map[string]json.RawMessage{},
			Source: snapshot.Source{RecordedAt: "2026-12-27T12:00:00Z"}}
		env, err := replay.New(seed, replay.Options{})
		if err != nil {
			t.Fatalf("%s: %v", sy.name, err)
		}
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && r.URL.Path == "/api/config/export" { // the replay has no configuration store
				out := map[string]any{"format": "llm-scheduler-config/1", "revision": 1, "exported_at": 0}
				for k, v := range sy.doc {
					out[k] = v
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
			env.API.ServeHTTP(w, r)
		}))
		rec := &snapshot.Recorder{Base: front.URL, Tool: "synthetic", Now: func() time.Time { return time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC) }}
		s, m, err := rec.Record(context.Background())
		front.Close()
		env.Close()
		if err != nil {
			t.Fatalf("%s: %v", sy.name, err)
		}
		s.Source.Synthetic = true
		s.Missing = []string{} // every input is the fixture's
		gen := map[string]string{}
		for g, r := range m.Names {
			gen[r] = strings.SplitN(g, "#", 2)[0]
		}
		for i, n := range s.Nodes {
			for _, f := range sy.nodes {
				if gen[f.ID] == n.ID {
					s.Nodes[i].HeadroomMiB, s.Nodes[i].SharedMemory, s.Nodes[i].LinkMBs, s.Nodes[i].SettleMS = f.HeadroomMiB, f.SharedMemory, f.LinkMBs, f.SettleMS
					s.Nodes[i].Derived = nil
				}
			}
		}
		b, err := s.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if found, _ := snapshot.Check(b, m.Real()); len(found) > 0 {
			t.Fatalf("%s: %v", sy.name, found)
		}
		if err := os.MkdirAll(snapDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(snapDir, sy.name+".json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
