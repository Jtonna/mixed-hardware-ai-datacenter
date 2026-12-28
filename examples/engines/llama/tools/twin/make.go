package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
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
	Action  string         `json:"action"` // create, unchanged, refused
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
}

// placement is how a kind: llama profile is placed, and which script twins
// it: single.star (one node hosting itself), split.star (a forced split
// hosted on its first node) or server_hosted.star (host: server, the
// forced nodes as rpc-server workers).
type placement struct {
	file    string // the script's file name
	script  string // its source
	server  bool   // llama-server on the scheduler's machine
	nodes   []string
	weights []int64 // tensor_split; nil for one node
	total   int64
	// goTimeout: the script computes Go's load timeout itself when
	// ready_timeout_s is left out (load_timeout_s, link_mbs)
	goTimeout bool
}

// placementOf is p's placement, or the refusal that says why no script
// twins it yet.
func placementOf(p map[string]any) (placement, error) {
	var pl placement
	for _, f := range list(p["force_nodes"]) {
		pl.nodes = append(pl.nodes, str(f))
	}
	n := len(pl.nodes)
	if n == 0 {
		return pl, refuse("no force_nodes: an automatic placement is chosen at load time by the placer; it waits for library placement (step R7)")
	}
	switch h := str(p["host"]); {
	case h == "server":
		pl.file, pl.script, pl.server, pl.goTimeout = "server_hosted.star", profiles.ServerHosted, true, true
	case h == "node" && n == 1:
		pl.file, pl.script = "single.star", profiles.Single
	case h == "node":
		pl.file, pl.script = "split.star", profiles.Split
	case n > 1:
		return pl, refuse("host %q (empty: chosen at load time): Go chooses the host among the forced nodes (hostauto.go chooseHostAs) from figures no script can see yet: each node's memory rows when IT hosts (the projection of that order and the measured peaks), host RAM on a discrete GPU, and the fallback hosts; the twin would fix one choice", h)
	default:
		return pl, refuse("host %q: single.star hosts on the named node only (host: node)", h)
	}
	ts := list(p["tensor_split"])
	switch {
	case n == 1 && len(ts) > 0:
		return pl, refuse("tensor_split on a one-node profile")
	case n > 1 && len(ts) != n:
		return pl, refuse("tensor_split has %d weights for %d forced nodes: without one weight per node Go splits by budgets or the steady split, live state a twin cannot copy (step R7)", len(ts), n)
	}
	for i, w := range ts {
		v, ok := num(w)
		if !ok || v < 0 {
			return pl, refuse("tensor_split[%d] %v is not a whole number of 0 or more", i, w)
		}
		pl.weights, pl.total = append(pl.weights, v), pl.total+v
	}
	if n > 1 && pl.total <= 0 {
		return pl, refuse("tensor_split adds up to 0")
	}
	return pl, nil
}

// checkGoPlan refuses a Go plan the twin cannot copy: one that does not
// start, evicts, places other nodes or in another order, hosts elsewhere,
// or splits other than the weights say.
func checkGoPlan(plan map[string]any, pl placement) error {
	if a := str(plan["action"]); a != "start" {
		return refuse("the Go plan says %q, not start: make the twin while the profile could start (%s)", a, str(plan["reason"]))
	}
	if v := list(plan["victims"]); len(v) > 0 {
		return refuse("the Go plan evicts %d instance(s): make the twin on an idle node", len(v))
	}
	pls := list(plan["placement"])
	var placed []string
	for _, n := range pls {
		placed = append(placed, str(obj(n)["id"]))
		if obj(n)["local"] == true {
			return refuse("the Go plan places layers on the scheduler's machine (local_device): a script role there takes no device memory")
		}
	}
	host, where := pl.nodes[0], "hosted on the first"
	if pl.server {
		host, where = "", "hosted on the scheduler's machine"
		if h := str(plan["host"]); h != "server" {
			return refuse("the Go plan hosts on %q, not the scheduler's machine", h)
		}
	}
	if strings.Join(placed, "\x00") != strings.Join(pl.nodes, "\x00") || str(plan["host_node"]) != host {
		return refuse("the Go plan does not place the profile on its forced nodes in order, %s (placement %v, host %s)", where, placed, str(plan["host_node"]))
	}
	for i, w := range pl.weights {
		if sh, ok := fnum(obj(pls[i])["share"]); ok && math.Abs(sh-float64(w)/float64(pl.total)) > 1e-9 {
			return refuse("the Go plan gives %s a share of %v, tensor_split gives %d/%d", pl.nodes[i], sh, w, pl.total)
		}
	}
	return nil
}

// twinBody generates P's twin from the kind: llama profile p, the Go plan
// of p, the settings in force and the configuration's engine_settings.
func twinBody(name string, p, plan, settings, engineSettings map[string]any, in MakeIn) (map[string]any, []string, error) {
	var notes []string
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
	for _, k := range keys {
		if !carried[k] && !notCarried[k] {
			return nil, nil, refuse("setting %s cannot be expressed by the twin scripts", k)
		}
	}
	pl, err := placementOf(p)
	if err != nil {
		return nil, nil, err
	}
	if err := checkGoPlan(plan, pl); err != nil {
		return nil, nil, err
	}
	ctx, _ := num(p["ctx"])
	if pc, ok := num(plan["ctx"]); ok && pc != ctx {
		return nil, nil, refuse("ctx: the Go plan runs ctx %d, the profile says %d (trained-context cap)", pc, ctx)
	}
	willTake := map[string]int64{}
	for _, n := range list(obj(plan["memory"])["nodes"]) {
		w, _ := num(obj(n)["will_take_mib"])
		willTake[str(obj(n)["id"])] = w
	}
	for _, n := range pl.nodes {
		if willTake[n] <= 0 {
			return nil, nil, refuse("the Go plan has no memory row (will_take_mib) for %s: its need is not known yet", n)
		}
	}

	opts := map[string]any{"model": str(p["model"]), "ctx": ctx}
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
	hm := obj(plan["host_memory"])
	switch {
	case pl.file == "single.star":
		opts["node"], opts["device_mib"] = pl.nodes[0], willTake[pl.nodes[0]]
	default:
		for i, n := range pl.nodes {
			opts[fmt.Sprintf("node_%d", i+1)] = n
			opts[fmt.Sprintf("device_mib_%d", i+1)] = willTake[n]
			if pl.weights != nil {
				opts[fmt.Sprintf("weight_%d", i+1)] = pl.weights[i]
			}
		}
		notes = append(notes, "needs are the Go plan's figures at make time, a snapshot: twin plan compares them again before the swap")
	}
	switch {
	case pl.server && hm["size_unknown"] == true:
		// the checkpoint size is learned at the first load: Go's host
		// figure then rises, and a twin made now would keep the low one
		return nil, nil, refuse("host_memory.size_unknown: Go's host memory figure for %s is not known until a load logs the checkpoint size, and a twin made now would keep the low figure while Go's rises; load %s once under Go, then make", name, name)
	case pl.server:
		// llama-server's RAM on the scheduler's machine: what Go's budget
		// rule counts there for this profile (hostbudget.go), or nothing
		ram := int64(0)
		if hr := obj(plan["host_room"]); hr != nil {
			ram, _ = num(hr["this_mib"])
		} else {
			notes = append(notes, "host_ram_mib 0: the Go plan counts no host memory on the scheduler's machine for this profile (no host_room)")
		}
		opts["host_ram_mib"] = ram
	case hm["counted"] == true:
		return nil, nil, refuse("host_memory: Go counts host memory in this node's reservation (count_host_memory); %s cannot copy that figure", pl.file)
	}
	if pl.file == "split.star" {
		// n_layer: the device order's share rule (above 1/(n_layer+1));
		// with the host above one half any layer count gives the same order
		switch {
		case in.NLayer >= 0:
			opts["n_layer"] = in.NLayer
		case 2*pl.weights[0] > pl.total:
			opts["n_layer"] = int64(0)
			notes = append(notes, "n_layer 0: the host's share is above one half, so the device order needs no layer count")
		default:
			return nil, nil, refuse("n_layer: the host's share %d/%d is at most one half, so the device order depends on the model's layer count, which no allowed route gives: pass --n-layer %s=<GGUF block_count>", pl.weights[0], pl.total, name)
		}
	}
	switch lt := str(p["load_timeout"]); {
	case lt != "":
		d, err := time.ParseDuration(lt)
		if err != nil || d <= 0 {
			return nil, nil, refuse("load_timeout %q is not a duration", lt)
		}
		opts["ready_timeout_s"] = int64(math.Ceil(d.Seconds()))
	case in.TimeoutS > 0:
		opts["ready_timeout_s"] = in.TimeoutS
		notes = append(notes, fmt.Sprintf("ready_timeout_s %d from --ready-timeout", in.TimeoutS))
	case pl.goTimeout:
		notes = append(notes, "ready_timeout_s left out: the script computes Go's load timeout from the model size and the nodes' link_mbs")
	default:
		return nil, nil, refuse("load timeout: the profile has no load_timeout, and Go's formula (120 s + 2 x file bytes x share / link speed) reads figures no allowed route gives: pass --ready-timeout %s=<seconds>", name)
	}
	if _, ok := p["needs_mib"]; ok {
		notes = append(notes, "needs_mib not carried: the device needs are the Go plan's will_take")
	}

	src, err := scriptWithCL(pl.script, settings)
	if err != nil {
		return nil, nil, err
	}
	if err := checkEngineSettings(src, settings, engineSettings); err != nil {
		return nil, nil, err
	}
	body := map[string]any{"kind": "script", "stage": "test", "script": src, "options": opts,
		"engines":     map[string]any{"llama": in.Build},
		"description": twinDescription(name, pl.file, in.Build) + " Made by the twin tool."}
	for _, k := range []string{"ttl", "stall_timeout"} {
		if v, ok := p[k]; ok {
			body[k] = v
		}
	}
	return body, notes, nil
}

// clLine is one entry of a script's CL table: `    "key": value,`.
var clLine = regexp.MustCompile(`^(\s*)"([a-z0-9_]+)":\s*(.*?),\s*$`)

// clSetting: a CL value that is a literal (True, False, a whole number) is
// a copy of the setting of the same name; any other (MODELS) is not.
var clSetting = regexp.MustCompile(`^(True|False|-?[0-9]+)$`)

// scriptWithCL is a profile script with the literal entries of its CL
// table set to the settings in force (GET /api/config/settings).
func scriptWithCL(src string, settings map[string]any) (string, error) {
	lines := strings.Split(src, "\n")
	in, seen := false, false
	for i, line := range lines {
		switch {
		case line == "CL = {":
			in, seen = true, true
			continue
		case in && line == "}":
			in = false
			continue
		case !in:
			continue
		}
		m := clLine.FindStringSubmatch(line)
		if m == nil {
			return "", fmt.Errorf("the profile script's CL line %d is not \"key\": value,", i+1)
		}
		if !clSetting.MatchString(m[3]) {
			continue
		}
		v, ok := settings[m[2]]
		if !ok {
			return "", refuse("setting %s is not in GET /api/config/settings", m[2])
		}
		lit, err := starLiteral(m[2], v)
		if err != nil {
			return "", err
		}
		lines[i] = fmt.Sprintf("%s%q: %s,", m[1], m[2], lit)
	}
	switch {
	case !seen:
		return "", fmt.Errorf("the profile script has no CL table")
	case in:
		return "", fmt.Errorf("the profile script's CL table has no end")
	}
	return strings.Join(lines, "\n"), nil
}

// starLiteral is setting k's value v as a Starlark literal.
func starLiteral(k string, v any) (string, error) {
	if b, ok := v.(bool); ok {
		return map[bool]string{true: "True", false: "False"}[b], nil
	}
	n, ok := num(v)
	if !ok {
		return "", refuse("setting %s is %v, not a whole number", k, v)
	}
	return fmt.Sprint(n), nil
}

// checkEngineSettings refuses a twin whose script reads
// engine_settings("llama") (cluster_settings) while the configuration
// sets a key of its CL table there to another value than Go reads: the
// twin would launch with it, the Go path does not.
func checkEngineSettings(src string, settings, engineSettings map[string]any) error {
	es := obj(engineSettings["llama"])
	if !strings.Contains(src, "cluster_settings(CL)") || len(es) == 0 {
		return nil
	}
	keys := make([]string, 0, len(es))
	for k := range es {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !strings.Contains(src, fmt.Sprintf("    %q: ", k)) {
			continue // not in the CL table: the script does not read it
		}
		if s, ok := settings[k]; !ok || fmt.Sprint(canon(s)) != fmt.Sprint(canon(es[k])) {
			return refuse("engine_settings.llama.%s is %v, the setting the Go path reads is %v: the twin would launch with another value", k, es[k], settings[k])
		}
	}
	return nil
}

// twinDescription names a twin's profile, script file and build.
func twinDescription(name, file, build string) string {
	return fmt.Sprintf("Script twin of %s (%s, llama build %s).", name, file, short(build))
}

// scriptFileOf names the profile script a twin's script was made from:
// make changes only the script's CL table, so the text before it is the
// script's own.
func scriptFileOf(src string) string {
	head := func(s string) string {
		h, _, _ := strings.Cut(s, "\nCL = {\n")
		return h
	}
	for _, s := range []struct{ file, src string }{{"single.star", profiles.Single}, {"split.star", profiles.Split}, {"server_hosted.star", profiles.ServerHosted}} {
		if head(src) == head(s.src) {
			return s.file
		}
	}
	return "a profile script"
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
func Make(ctx context.Context, c *Client, names []string, build string, timeouts, nLayers map[string]int64, apply bool) (*MakeOut, error) {
	if err := batchSize(names); err != nil {
		return nil, err
	}
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := c.Settings(ctx)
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
		res, err := makeOne(ctx, c, ex, settings, name, MakeIn{Build: build, TimeoutS: timeouts[name], NLayer: nl})
		switch {
		case err != nil:
			if _, ok := err.(refusal); !ok {
				return nil, err
			}
			r.Action, r.Refused, refusedAny = "refused", err.Error(), true
		default:
			r.Action, r.Body, r.Notes = res.action, res.body, res.notes
			if res.action == "create" {
				next[r.Twin] = res.body
				changes++
			}
		}
		out.Profiles = append(out.Profiles, r)
	}
	if refusedAny || changes == 0 {
		return out, nil
	}
	body := ex.Body(next, fmt.Sprintf("twin make: %d twin(s) at stage test: %s", changes, strings.Join(names, ", ")))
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

func makeOne(ctx context.Context, c *Client, ex *Export, settings map[string]any, name string, in MakeIn) (madeTwin, error) {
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
	plan, err := c.Plan(ctx, name)
	if err != nil {
		return madeTwin{}, fmt.Errorf("plan of %s: %w", name, err)
	}
	var es map[string]any
	if raw, ok := ex.Doc["engine_settings"]; ok {
		if err := json.Unmarshal(raw, &es); err != nil {
			return madeTwin{}, fmt.Errorf("engine_settings: %w", err)
		}
	}
	body, notes, err := twinBody(name, p, plan, settings, es, in)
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
