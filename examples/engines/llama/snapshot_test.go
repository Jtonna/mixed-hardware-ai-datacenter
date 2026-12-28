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
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"go.starlark.net/starlark"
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
		if u := s.Unreplayable(); len(u) > 0 {
			t.Logf("%s: not replayed: profiles %v were queued or not ready when recorded", file, u)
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

var placeLine = regexp.MustCompile(`PLACE ok=(True|False) reason=(\S*) ids=(\S*) budgets=(\S*) victims=([^\s"\\]*)`)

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

// snapPlaceVariants are the settings the snapshot differential runs under:
// as recorded, and with the settings the library turns into fleet.place
// arguments changed (the synthetic snapshots record the fill reserve off).
var snapPlaceVariants = []struct {
	name     string
	settings map[string]any
}{
	{"recorded", nil},
	{"fill-64", map[string]any{"fill_reserve_kib_per_token": 64.0}},
	{"fill-160", map[string]any{"fill_reserve_kib_per_token": 160.0}},
	{"max-pool-2", map[string]any{"max_pool": 2.0}},
	{"min-share-4000", map[string]any{"min_share_mib": 4000.0}},
}

// For each snapshot and settings variant: the Go plan of every kind: llama
// profile (the replay, which reproduces the recorded plans), against a
// script that asks fleet.place with the arguments the llama library's
// place_args gives (R7.2). (The plans' memory rows need projections, R6,
// so the fill reserve itself is compared in-package:
// internal/scheduler/libplaceargs_test.go.)
func TestSnapshotFleetPlaceMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	compared, kinds, skipped := map[string]int{}, map[string]int{}, map[string]string{}
	for file, s := range readSnapshots(t) {
		if u := s.Unreplayable(); len(u) > 0 {
			skipped[file] = fmt.Sprintf("queued or not ready when recorded: %v", u)
			continue
		}
		for _, v := range snapPlaceVariants {
			doc, err := config.ParseDocument(s.Config)
			if err != nil {
				t.Fatal(err)
			}
			for k, val := range v.settings {
				doc.Settings[k] = val
			}
			cfg, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }})
			if err != nil {
				t.Fatalf("%s %s: %v", file, v.name, err)
			}
			calls := map[string]string{}
			for _, name := range sortedKeys(s.Plans) {
				p := cfg.Profiles[name]
				if p == nil {
					skipped[file+"/"+name] = "no profile"
					continue
				}
				var rec map[string]any
				_ = json.Unmarshal(s.Plans[name], &rec)
				need, _ := rec["need_mib"].(float64) // the base need: the replay takes it from the recording
				calls[name] = strconv.Itoa(int(need)) + ", " + libPlaceArgs(t, g, th, p, cfg)
			}
			env, err := replay.New(s, replay.Options{Edit: func(d *config.Document) {
				for k, val := range v.settings {
					d.Settings[k] = val
				}
				for name, call := range calls {
					d.Profiles["place-"+name] = &config.ProfileSpec{Kind: "script", Script: placeScript(call)}
				}
			}})
			if err != nil {
				t.Fatalf("%s %s: %v", file, v.name, err)
			}
			for _, name := range sortedKeys(calls) {
				goPlan, err := env.Plan(name)
				if err != nil {
					t.Fatalf("%s %s %s: %v", file, v.name, name, err)
				}
				c, skip := placeCaseOf(name, cfg.Profiles[name], goPlan, calls[name])
				if skip != "" {
					skipped[v.name+"/"+file+"/"+name] = skip
					continue
				}
				got, err := env.Plan("place-" + name)
				if err != nil {
					t.Fatalf("%s %s %s: %v", file, v.name, name, err)
				}
				b, _ := json.Marshal(got)
				m := placeLine.FindStringSubmatch(string(b))
				if m == nil {
					t.Fatalf("%s %s %s: no PLACE line in the script plan: %s", file, v.name, name, b)
				}
				script := fmt.Sprintf("ok=%s reason=%s ids=%s budgets=%s victims=%s", m[1], m[2], m[3], m[4], sortedCSV(m[5]))
				if script != c.want {
					t.Errorf("%s %s %s (%s): fleet.place(%s)\n  script %s\n  go     %s", file, v.name, name, c.kind, c.call, script, c.want)
				}
				compared[v.name]++
				kinds[c.kind]++
			}
			env.Close()
		}
	}
	t.Logf("placements compared by variant: %v, by kind: %v", compared, kinds)
	for _, k := range sortedKeys(skipped) {
		t.Logf("skipped %s: %s", k, skipped[k])
	}
	// Pinned: as recorded, the synthetic snapshots give 18 placements (4
	// forced, 14 automatic; the busy fleet's 5 include 3 evictions), and
	// every variant compares all 18. Skipped by name: the busy fleet's two
	// profiles whose own instance runs. A new snapshot, or a plan that stops
	// being comparable, must change these on purpose. This is a
	// self-consistency check on synthetic snapshots, not a reproduction of
	// recorded live plans, until a live snapshot exists.
	const perVariant, forcedPer, autoPer = 18, 4, 14
	wantSkipped := map[string]string{}
	for _, v := range snapPlaceVariants {
		for _, name := range []string{"chat", "resident"} {
			wantSkipped[v.name+"/synthetic-busy.json/"+name] = "its own instance runs (a profile's script is not run while it does)"
		}
	}
	n := len(snapPlaceVariants)
	if compared["recorded"] != perVariant || kinds["forced"] != forcedPer*n || kinds["automatic"] != autoPer*n || !reflect.DeepEqual(skipped, wantSkipped) {
		t.Fatalf("compared %v (%v), skipped %v: want %d per variant (%d forced, %d automatic), skipped %v", compared, kinds, skipped, perVariant, forcedPer, autoPer, wantSkipped)
	}
	for _, v := range snapPlaceVariants {
		if compared[v.name] != perVariant {
			t.Errorf("variant %s: %d compared, want %d", v.name, compared[v.name], perVariant)
		}
	}
}

// profPlaceDict is profDict with what place_args reads.
func profPlaceDict(p *core.Profile) kv {
	return profDict(*p).with("force_nodes", nonNilS(p.ForceNodes)).with("allow_tiers", nonNilI(p.AllowTiers)).with("max_nodes", p.MaxNodes)
}

// clPlaceDict is clDict with what place_args reads.
func clPlaceDict(c *config.Config) kv {
	d := c.Defaults
	return clDict(c).with("max_pool", d.MaxPool).with("min_share_mib", d.MinShareMiB).with("fill_reserve_kib_per_token", d.FillReserveKiBPerToken)
}

// libPlaceArgs is the library's place_args for p as fleet.place keyword
// arguments, sorted.
func libPlaceArgs(t *testing.T, g starlark.StringDict, th *starlark.Thread, p *core.Profile, cfg *config.Config) string {
	t.Helper()
	v, err := starlark.Call(th, g["place_args"], starlark.Tuple{toStar(profPlaceDict(p)), toStar(clPlaceDict(cfg))}, nil)
	if err != nil {
		t.Fatalf("place_args: %v", err)
	}
	d, ok := v.(*starlark.Dict)
	if !ok {
		t.Fatalf("place_args: a %s, not a dict", v.Type())
	}
	var args []string
	for _, k := range d.Keys() {
		v, _, _ := d.Get(k)
		args = append(args, fmt.Sprintf("%s = %s", string(k.(starlark.String)), v.String()))
	}
	sort.Strings(args)
	return strings.Join(args, ", ")
}

type placeCase struct {
	profile, kind, call, want string
}

// placeCaseOf (skip "" when there is one) is the fleet.place call for a
// kind: llama profile's Go plan (call: its need and the library's
// arguments), when the need is measured and the answer is one fleet.place
// gives. want is the Go answer in the PLACE line's terms.
func placeCaseOf(name string, p *core.Profile, rec map[string]any, call string) (placeCase, string) {
	c := choiceOf(rec)
	if c.Action == "serve" || c.Action == "wait" {
		return placeCase{}, "its own instance runs (a profile's script is not run while it does)"
	}
	if measured, _ := rec["measured"].(bool); !measured {
		return placeCase{}, "an estimated need (R6's facts, R7.1)"
	}
	if need, _ := rec["need_mib"].(float64); !strings.HasPrefix(call, strconv.Itoa(int(need))+", ") {
		return placeCase{}, fmt.Sprintf("the Go plan's need %v is not the recorded one", need)
	}
	kind := "automatic"
	if len(p.ForceNodes) > 0 {
		kind = "forced"
	}
	want := ""
	switch {
	case len(c.Nodes) > 0:
		want = fmt.Sprintf("ok=True reason=- ids=%s budgets=%s victims=%s", joinOr(c.Nodes), joinOr(intsS(c.Budgets)), joinOr(c.Victims))
	default:
		r := refusalWord(c.Reason)
		if r == "" {
			return placeCase{}, "a refusal fleet.place does not make: " + c.Reason
		}
		want = fmt.Sprintf("ok=False reason=%s ids=- budgets=- victims=-", r)
	}
	return placeCase{profile: name, kind: kind, call: call, want: want}, ""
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

// sortedCSV sorts a comma-separated list ("-" for none), as choiceOf
// sorts the Go plan's victims.
func sortedCSV(s string) string {
	if s == "-" {
		return s
	}
	xs := strings.Split(s, ",")
	sort.Strings(xs)
	return strings.Join(xs, ",")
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
	// instances are loaded before the recording (a busy fleet, R7.6): the
	// nodes' figures above are before them; nodes and budgets are what the
	// loads take.
	instances []snapshot.Instance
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
		{name: "synthetic-busy", nodes: withAddrs(schedMachine(500), console("console-north", 13600), console("console-south", 13590),
			console("console-east", 12000), console("console-west", 9000), gpu("gpu-tower", 8000, 7000), gpu("gpu-laptop", 8000, 6500)),
			doc: map[string]any{"settings": settings, "profiles": map[string]any{
				"resident":     prof("resident.gguf", 20000, map[string]any{"ttl": "2h"}),
				"chat":         prof("chat.gguf", 5000, map[string]any{"ttl": "2h"}),
				"pair":         prof("pair.gguf", 20000, nil),
				"big":          prof("big.gguf", 45000, nil),
				"onto-idle":    prof("idle.gguf", 8000, map[string]any{"force_nodes": []string{"console-north"}}),
				"gpus":         prof("gpus.gguf", 12000, map[string]any{"allow_tiers": []int{2}}),
				"consoles-all": prof("consoles.gguf", 40000, map[string]any{"allow_tiers": []int{1}}),
			}},
			instances: []snapshot.Instance{
				{Profile: "resident", ReadySince: "2026-12-27T11:00:00Z", LastUsed: "2026-12-27T11:50:00Z"},
				{Profile: "chat", ReadySince: "2026-12-27T11:30:00Z", LastUsed: "2026-12-27T11:59:30Z", InFlight: 1},
			}},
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
			Source: snapshot.Source{RecordedAt: "2026-12-27T12:00:00Z"}, Instances: sy.instances}
		env, err := replay.New(seed, replay.Options{Seed: len(sy.instances) > 0})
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
