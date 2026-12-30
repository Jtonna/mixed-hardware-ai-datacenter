package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/inforce"
)

// TwinSuffix and LlamaSuffix name a profile's twin and, after the swap,
// its old kind: llama body.
const (
	TwinSuffix  = "--script"
	LlamaSuffix = "--llama"
	// MaxBatch is the most profiles one config import changes.
	MaxBatch = 8
)

// The fields of a kind: llama profile, by what the twin does with them.
var (
	// carried into the twin's options or onto the twin itself
	carried = map[string]bool{"model": true, "ctx": true, "parallel": true, "kv_quant": true, "flash_attn": true,
		"extra_args": true, "force_nodes": true, "tensor_split": true, "host": true, "load_timeout": true, "ttl": true, "stall_timeout": true}
	// not carried into the twin: the Go plan's figure stands in for
	// needs_mib; the rest belong to the name and move at the swap
	notCarried = map[string]bool{"needs_mib": true, "description": true, "stage": true, "aliases": true,
		"display_name": true, "kind": true, "engine": true, "generated": true}
)

// TwinResult is what make says about one profile.
type TwinResult struct {
	Profile string         `json:"profile"`
	Twin    string         `json:"twin"`
	Action  string         `json:"action"` // create, refresh, unchanged, refused
	Refused string         `json:"refused,omitempty"`
	Body    map[string]any `json:"body,omitempty"`
	Notes   []string       `json:"notes,omitempty"`
}

// refusal is a profile the script path cannot express.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, a ...any) error { return refusal{fmt.Sprintf(format, a...)} }

// MakeIn is what the operator gives for one profile besides its name.
type MakeIn struct {
	Build    string
	TimeoutS int64 // --ready-timeout (0: none)
	NLayer   int64 // --n-layer (-1: none)
	HostRAM  int64 // --host-ram (0: none)
	// KeepSplit: a group twin of an automatic placement keeps the weights
	// Weights, its own, in place of Go's split now.
	KeepSplit bool
	Weights   []int64
	// Digests are Build's platform digests (GET /api/engines): the
	// figures are recorded as copied on them (figures.go).
	Digests map[string]string
	// EngineSettings is engine_settings.llama of the revision read
	// (Config): what the twin's script lays over its CL table.
	EngineSettings map[string]any
	// Nodes are the nodes' facts and Runs the projection runs (groupFacts),
	// for a profile that may get a group twin.
	Nodes map[string]NodeFact
	Runs  []ProjRun
}

// twinBody generates P's twin from the kind: llama profile p, the Go plan
// of p and the settings in force: single.star for a profile forced to one
// node, group-split.star for an automatic placement or a forced split whose
// workers are of one kind (group.go), split.star for another forced split
// hosted on its first node.
func twinBody(name string, p, plan, settings map[string]any, in MakeIn) (map[string]any, []string, error) {
	var notes []string
	build, timeoutS := in.Build, in.TimeoutS
	if k := str(p["kind"]); k != "" && k != "llama" {
		return nil, nil, refuse("kind %s: only a kind: llama profile has a twin", k)
	}
	if e := str(p["engine"]); e != "" && e != "llama" {
		return nil, nil, refuse("engine %s: only the llama engine", e)
	}
	if g, ok := p["generated"].(bool); ok && g {
		return nil, nil, refuse("generated: a generated profile is not moved")
	}
	var keys []string
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	g, single, err := placeKind(p, plan, in.Nodes, in.Runs, in.Weights)
	if err != nil {
		return nil, nil, err
	}
	if settings["margin_refuses"] == true {
		return nil, nil, refuse("margin_refuses is on: Go keeps a margin above will_take_mib and a script does not")
	}
	asked := p
	if single != "" { // an automatic placement on one node with its own GPU
		q := maps.Clone(p)
		q["force_nodes"], q["host"] = []any{single}, "node"
		p = q
		notes = append(notes, fmt.Sprintf("the twin names node %s, where the Go plan puts the profile: its device memory is its own, so it is no group's", single))
	}
	for _, k := range keys {
		if !carried[k] && !notCarried[k] && !(k == "max_nodes" && (g != nil || single != "")) {
			return nil, nil, refuse("setting %s cannot be expressed by single.star or split.star", k)
		}
	}
	fn := list(p["force_nodes"])
	split := len(fn) > 1 && g == nil
	switch h := str(p["host"]); {
	case h == "node" || g != nil:
	case h == "server":
		return nil, nil, refuse("host server: llama-server runs on the scheduler's machine, and single.star and split.star place no role there (fleet.local), so no twin can serve this way")
	case split:
		return nil, nil, refuse("host %q (empty: chosen at load time): Go chooses the host among the forced nodes (hostauto.go chooseHostAs) from figures no script can see yet: each node's memory rows when IT hosts (the projection of that order and the measured peaks), host RAM on a discrete GPU, and the fallback hosts; the twin would fix one choice", h)
	default:
		return nil, nil, refuse("host %q: single.star hosts on the named node only (host: node)", h)
	}
	ram, more, err := statedRAM(name, asked, plan, settings, in)
	if err != nil {
		return nil, nil, err
	}
	notes = append(notes, more...)
	ts := list(p["tensor_split"])
	if g != nil {
		fn = nil
		for _, id := range g.nodes {
			fn = append(fn, id)
		}
	}
	if split && len(ts) != len(fn) {
		return nil, nil, refuse("tensor_split has %d weights for %d forced nodes: without one weight per node Go splits by budgets or the steady split, live state a twin cannot copy (step R7)", len(ts), len(fn))
	}
	if !split && g == nil && len(ts) > 0 {
		return nil, nil, refuse("tensor_split on a one-node profile")
	}
	node := str(fn[0])
	var nodes []string
	for _, f := range fn {
		nodes = append(nodes, str(f))
	}

	// the Go plan: the forced nodes in order, no eviction, the figures copied
	if a := str(plan["action"]); a != "start" {
		return nil, nil, refuse("the Go plan says %q, not start: make the twin while the profile could start (%s)", a, str(plan["reason"]))
	}
	if v := list(plan["victims"]); len(v) > 0 {
		return nil, nil, refuse("the Go plan evicts %d instance(s): make the twin on an idle node", len(v))
	}
	pls := list(plan["placement"])
	if g != nil || single != "" { // the plan's real nodes (goParts)
		pls = list(obj(plan["memory"])["nodes"])
	}
	var placed []string
	for _, n := range pls {
		placed = append(placed, str(obj(n)["id"]))
	}
	if strings.Join(placed, "\x00") != strings.Join(nodes, "\x00") || str(plan["host_node"]) != node {
		return nil, nil, refuse("the Go plan does not place the profile on its forced nodes in order, hosted on the first (placement %v, host %s)", placed, str(plan["host_node"]))
	}
	ctx, _ := num(p["ctx"])
	if pc, ok := num(plan["ctx"]); ok && pc != ctx {
		return nil, nil, refuse("ctx: the Go plan runs ctx %d, the profile says %d (trained-context cap)", pc, ctx)
	}
	if hm := obj(plan["host_memory"]); hm != nil && hm["counted"] == true && g != nil && in.Nodes[node].Shared && hm["size_unknown"] != true {
		notes = append(notes, "the host's need holds the host memory Go counts there (count_host_memory)")
	} else if hm != nil && hm["counted"] == true {
		return nil, nil, refuse("host_memory: Go counts host memory in this node's reservation (count_host_memory); single.star cannot copy that figure")
	}
	willTake, rows := map[string]int64{}, map[string]map[string]any{}
	for _, n := range list(obj(plan["memory"])["nodes"]) {
		w, _ := num(obj(n)["will_take_mib"])
		willTake[str(obj(n)["id"])], rows[str(obj(n)["id"])] = w, obj(n)
	}
	for _, n := range nodes {
		if willTake[n] <= 0 {
			return nil, nil, refuse("the Go plan has no memory row (will_take_mib) for %s: its need is not known yet", n)
		}
	}

	opts := map[string]any{"model": str(p["model"]), "ctx": ctx}
	script, scriptName := profiles.Single, "single.star"
	if g != nil {
		script, scriptName = profiles.GroupSplit, "group-split.star"
		o, more, err := g.options(name, willTake, in.NLayer)
		if err != nil {
			return nil, nil, err
		}
		if draftArgs(list(p["extra_args"])) {
			return nil, nil, refuse("a draft model (extra_args -md): its buffers are in Go's self-check but not in the plan check's rows, so no figure can be copied for it")
		}
		maps.Copy(opts, o)
		for i := range g.nodes {
			if ram > 0 { // one per part, or none
				opts[fmt.Sprintf("ram_mib_%d", i+1)] = ram
				ram = 0
			} else if opts["ram_mib_1"] != nil {
				opts[fmt.Sprintf("ram_mib_%d", i+1)] = int64(0)
			}
		}
		notes = append(notes, more...)
	} else if !split {
		opts["node"], opts["device_mib"] = node, willTake[node]
		if ram > 0 {
			opts["ram_mib"] = ram
		}
		if draftArgs(list(p["extra_args"])) {
			return nil, nil, refuse("a draft model (extra_args -md): its buffers are in Go's self-check but not in the plan check's rows, so the twin's buffers_mib cannot be copied")
		}
		failed := str(obj(obj(plan["memory"])["projection"])["self_check"]) == "failed"
		if buf, dev, ok := inforce.Buffers(rowOf(rows[node]), failed); ok {
			opts["buffers_mib"], opts["buffers_device_mib"] = buf, dev
		} else {
			notes = append(notes, "buffers_mib not written: the Go plan's row for "+node+" has no projected figures, so the twin has nothing to check its load log against (twin swap refuses it)")
		}
		hm := obj(plan["host_memory"])
		cell, _ := fnum(hm["cell_mib"])
		if fam, cellMiB, unknown, ok := inforce.Options(inforce.Checkpoint{Family: str(hm["family"]), CellMiB: cell,
			SizeUnknown: hm["size_unknown"] == true, FromLog: hm["from_log"] == true}); ok {
			opts["ckpt_family"], opts["ckpt_cell_mib"], opts["ckpt_unknown"] = fam, cellMiB, unknown
		}
	} else {
		script, scriptName = profiles.Split, "split.star"
		var weights []int64
		var total int64
		for i, w := range ts {
			v, ok := num(w)
			if !ok || v < 0 {
				return nil, nil, refuse("tensor_split[%d] %v is not a whole number of 0 or more", i, w)
			}
			weights, total = append(weights, v), total+v
		}
		if total <= 0 {
			return nil, nil, refuse("tensor_split adds up to 0")
		}
		for i, n := range nodes {
			opts[fmt.Sprintf("node_%d", i+1)] = n
			opts[fmt.Sprintf("weight_%d", i+1)] = weights[i]
			opts[fmt.Sprintf("device_mib_%d", i+1)] = willTake[n]
		}
		// n_layer: the device order's share rule (above 1/(n_layer+1));
		// with the host above one half any layer count gives the same order
		switch {
		case in.NLayer >= 0:
			opts["n_layer"] = in.NLayer
		case 2*weights[0] > total:
			opts["n_layer"] = int64(0)
			notes = append(notes, "n_layer 0: the host's share is above one half, so the device order needs no layer count")
		default:
			return nil, nil, refuse("n_layer: the host's share %d/%d is at most one half, so the device order depends on the model's layer count, which no allowed route gives: pass --n-layer %s=<GGUF block_count>", weights[0], total, name)
		}
		notes = append(notes, "needs are the Go plan's will_take per node at make time, a snapshot: twin plan compares them again before the swap")
	}
	for _, k := range []string{"parallel", "kv_quant", "flash_attn"} {
		if v, ok := p[k]; ok {
			opts[k] = v
		}
	}
	for i, a := range list(p["extra_args"]) {
		s, ok := a.(string)
		if !ok {
			return nil, nil, refuse("extra_args[%d] is not a string", i)
		}
		opts[fmt.Sprintf("extra_arg_%d", i+1)] = s
	}
	switch lt := str(p["load_timeout"]); {
	case lt != "":
		d, err := time.ParseDuration(lt)
		if err != nil || d <= 0 {
			return nil, nil, refuse("load_timeout %q is not a duration", lt)
		}
		opts["ready_timeout_s"] = int64(math.Ceil(d.Seconds()))
	case timeoutS > 0:
		opts["ready_timeout_s"] = timeoutS
		notes = append(notes, fmt.Sprintf("ready_timeout_s %d from --ready-timeout", timeoutS))
	default:
		return nil, nil, refuse("load timeout: the profile has no load_timeout, and Go's formula (120 s + 2 x file bytes x share / link speed) reads figures no allowed route gives: pass --ready-timeout %s=<seconds>", name)
	}
	if _, ok := p["needs_mib"]; ok {
		notes = append(notes, "needs_mib not carried: the device needs are the Go plan's will_take")
	}

	// the figures hold for this build's programs only (figures.go): the
	// pin and the record are always written together
	opts["figures_build"], opts["figures_digests"] = in.Build, figuresDigests(in.Digests)

	// the script with its CL table at the settings. cltable.ForTwin is the
	// only writer of a twin's table, and the scheduler's differential
	// (TestR5_MadeTwinReservesAsGo) makes its twins with it too: keep no
	// list of keys and no second writer here.
	src, err := cltable.ForTwin(script, lib.Llama, settings, in.EngineSettings)
	if err != nil {
		return nil, nil, refuse("%v", err)
	}
	body := map[string]any{"kind": "script", "stage": "test", "script": src, "options": opts,
		"engines":     map[string]any{"llama": build},
		"description": twinDescription(name, scriptName, build) + " Made by the twin tool."}
	for _, k := range []string{"ttl", "stall_timeout"} {
		if v, ok := p[k]; ok {
			body[k] = v
		}
	}
	return body, notes, nil
}

// twinDescription names a twin's profile, script and build.
func twinDescription(name, script, build string) string {
	return fmt.Sprintf("Script twin of %s (%s, llama build %s).", name, script, short(build))
}

// scriptName is the script a twin with these options runs.
func scriptName(opts map[string]any) string {
	weights, _ := twinWeights(opts)
	switch {
	case opts["group_platform"] != nil:
		return "group-split.star"
	case len(weights) > 0:
		return "split.star"
	}
	return "single.star"
}

func short(build string) string {
	if len(build) > 12 {
		return build[:12]
	}
	return build
}

// sameBody compares two profile bodies as JSON values.
func sameBody(a, b map[string]any) bool {
	return reflect.DeepEqual(canon(a), canon(b))
}

func canon(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// bodyHash is the sha256 of a profile body as canonical JSON.
func bodyHash(p map[string]any) string {
	b, _ := json.Marshal(canon(p)) // map keys sorted
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// MakeOut is the make subcommand's answer.
type MakeOut struct {
	Revision    int64         `json:"revision_read"`
	Profiles    []TwinResult  `json:"profiles"`
	Import      *ImportResult `json:"import,omitempty"`
	NewRevision int64         `json:"new_revision,omitempty"`
	Applied     bool          `json:"applied"`
}

// Make generates the twins of names and, with apply, imports them in one
// revision. A profile that is refused stops the batch: nothing is imported.
// With refresh it makes existing twins' figures again instead
// (refresh.go), swapped or not.
func Make(ctx context.Context, c *Client, names []string, build string, timeouts, nLayers, hostRAMs map[string]int64, refresh, apply bool) (*MakeOut, error) {
	if err := batchSize(names); err != nil {
		return nil, err
	}
	cfg, err := c.ConfigNow(ctx) // the export and the settings of one revision
	if err != nil {
		return nil, err
	}
	ex, settings := cfg.Export, cfg.Settings
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	out := &MakeOut{Revision: ex.Revision}
	next := cloneProfiles(ex.Profiles)
	changes, refusedAny := 0, false
	for _, name := range names {
		r := TwinResult{Profile: name, Twin: name + TwinSuffix}
		nl, ok := nLayers[name]
		if !ok {
			nl = -1
		}
		in := MakeIn{Build: build, TimeoutS: timeouts[name], NLayer: nl, HostRAM: hostRAMs[name], EngineSettings: cfg.EngineSettings}
		var res madeTwin
		if refresh {
			r.Twin, res, err = refreshOne(ctx, c, ex, settings, eng, name, in)
			if r.Twin == "" {
				r.Twin = name + TwinSuffix
			}
		} else {
			res, err = makeOne(ctx, c, ex, settings, eng, name, in)
		}
		switch {
		case err != nil:
			if _, ok := err.(refusal); !ok {
				return nil, err
			}
			r.Action, r.Refused, refusedAny = "refused", err.Error(), true
		default:
			r.Action, r.Body, r.Notes = res.action, res.body, res.notes
			if res.action == "create" || res.action == "refresh" {
				next[r.Twin] = res.body
				changes++
			}
		}
		out.Profiles = append(out.Profiles, r)
	}
	if refusedAny || changes == 0 {
		return out, nil
	}
	what := fmt.Sprintf("twin make: %d twin(s) at stage test: %s", changes, strings.Join(names, ", "))
	if refresh {
		what = fmt.Sprintf("twin make --refresh: the figures of %d twin(s) made again on llama build %s: %s", changes, build, strings.Join(names, ", "))
	}
	body := ex.Body(next, what)
	res, err := c.Import(ctx, body, ex.Revision, !apply)
	if err != nil {
		return nil, err
	}
	out.Import, out.Applied = res, apply
	if apply {
		out.NewRevision = res.Revision
	}
	return out, nil
}

type madeTwin struct {
	action string
	body   map[string]any
	notes  []string
}

func makeOne(ctx context.Context, c *Client, ex *Export, settings map[string]any, eng Engines, name string, in MakeIn) (madeTwin, error) {
	p, ok := ex.Profiles[name]
	if !ok {
		return madeTwin{}, refuse("no profile %s", name)
	}
	if _, swapped := ex.Profiles[name+LlamaSuffix]; swapped || str(p["kind"]) == "script" {
		return madeTwin{}, refuse("%s is already swapped (it is kind %s; %s%s exists: %v)", name, kindOf(p), name, LlamaSuffix, swapped)
	}
	old, exists := ex.Profiles[name+TwinSuffix]
	if in.Build == "" && exists {
		in.Build = str(obj(old["engines"])["llama"])
	}
	if in.Build == "" {
		return madeTwin{}, refuse("--build is required: the twin pins the llama engine build")
	}
	d, ok := eng.Builds[in.Build]
	if !ok || len(d) == 0 {
		return madeTwin{}, refuse("llama build %s is not in the engine store with programs (GET /api/engines): its figures cannot be recorded", in.Build)
	}
	if err := sameLibrary(ctx, c, in.Build); err != nil { // library.go
		return madeTwin{}, err
	}
	in.Digests = d
	plan, err := c.Plan(ctx, name)
	if err != nil {
		return madeTwin{}, fmt.Errorf("plan of %s: %w", name, err)
	}
	if err := projectedOn(name, plan, in.Build); err != nil { // figures.go
		return madeTwin{}, err
	}
	if in.Nodes, in.Runs, err = groupFacts(ctx, c, p, plan); err != nil {
		return madeTwin{}, err
	}
	body, notes, err := twinBody(name, p, plan, settings, in)
	if err != nil {
		return madeTwin{}, err
	}
	if exists {
		if sameBody(old, body) {
			return madeTwin{action: "unchanged", body: body, notes: notes}, nil
		}
		return madeTwin{}, refuse("%s%s exists with another body: remove it or bring it in line by hand first", name, TwinSuffix)
	}
	return madeTwin{action: "create", body: body, notes: notes}, nil
}

func kindOf(p map[string]any) string {
	if k := str(p["kind"]); k != "" {
		return k
	}
	return "llama"
}

func cloneProfiles(in map[string]map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func batchSize(names []string) error {
	switch {
	case len(names) == 0:
		return fmt.Errorf("--profiles names no profile")
	case len(names) > MaxBatch:
		return fmt.Errorf("refused: %d profiles; at most %d per config import", len(names), MaxBatch)
	}
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			return fmt.Errorf("--profiles names %s twice", n)
		}
		seen[n] = true
	}
	return nil
}

// rowOf is a plan check memory row as inforce reads it.
func rowOf(row map[string]any) inforce.Row {
	m, ok := num(row["projected_model_mib"])
	c, _ := num(row["projected_context_mib"])
	k, _ := num(row["projected_compute_mib"])
	o, _ := num(row["projected_output_mib"])
	self, _ := num(row["projected_self_mib"])
	return inforce.Row{ModelMiB: m, ContextMiB: c, ComputeMiB: k, OutputMiB: o, SelfMiB: self, Projected: ok}
}

// draftArgs: the arguments name a draft model.
func draftArgs(args []any) bool {
	for _, a := range args {
		if s := str(a); s == "-md" || s == "--model-draft" || strings.HasPrefix(s, "--model-draft=") {
			return true
		}
	}
	return false
}
