package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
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
		"extra_args": true, "force_nodes": true, "host": true, "load_timeout": true, "ttl": true, "stall_timeout": true}
	// not carried into the twin: the Go plan's figure stands in for
	// needs_mib; the rest belong to the name and move at the swap
	notCarried = map[string]bool{"needs_mib": true, "description": true, "stage": true, "aliases": true,
		"display_name": true, "kind": true, "engine": true, "generated": true}
)

// clKeys are single.star's CL table, in the file's order.
var clKeys = []string{"node_host_cache_ram_mib", "ctx_checkpoints", "checkpoint_near_min_step", "ctx_checkpoints_device",
	"host_no_mmap", "worker_model_dir", "host_device_first"}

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

// twinBody generates P's twin from the kind: llama profile p, the Go plan
// of p, the settings in force and the build to pin. timeoutS is the
// operator's --ready-timeout for p (0: none given).
func twinBody(name string, p, plan, settings map[string]any, build string, timeoutS int64) (map[string]any, []string, error) {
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
			return nil, nil, refuse("setting %s cannot be expressed by single.star", k)
		}
	}
	if h := str(p["host"]); h != "node" {
		return nil, nil, refuse("host %q: single.star hosts on the named node only (host: node)", h)
	}
	fn := list(p["force_nodes"])
	if len(fn) != 1 {
		return nil, nil, refuse("force_nodes has %d nodes: single.star runs on exactly one named node", len(fn))
	}
	node := str(fn[0])

	// the Go plan: one node, that node, no eviction, and the figures copied
	if a := str(plan["action"]); a != "start" {
		return nil, nil, refuse("the Go plan says %q, not start: make the twin while the profile could start (%s)", a, str(plan["reason"]))
	}
	if v := list(plan["victims"]); len(v) > 0 {
		return nil, nil, refuse("the Go plan evicts %d instance(s): make the twin on an idle node", len(v))
	}
	pls := list(plan["placement"])
	if len(pls) != 1 || str(obj(pls[0])["id"]) != node || str(plan["host_node"]) != node {
		return nil, nil, refuse("the Go plan does not place the profile on its one forced node alone")
	}
	ctx, _ := num(p["ctx"])
	if pc, ok := num(plan["ctx"]); ok && pc != ctx {
		return nil, nil, refuse("ctx: the Go plan runs ctx %d, the profile says %d (trained-context cap)", pc, ctx)
	}
	if hm := obj(plan["host_memory"]); hm != nil && hm["counted"] == true {
		return nil, nil, refuse("host_memory: Go counts host memory in this node's reservation (count_host_memory); single.star cannot copy that figure")
	}
	var willTake int64 = -1
	for _, n := range list(obj(plan["memory"])["nodes"]) {
		if str(obj(n)["id"]) == node {
			willTake, _ = num(obj(n)["will_take_mib"])
		}
	}
	if willTake <= 0 {
		return nil, nil, refuse("the Go plan has no memory row (will_take_mib) for the node: its need is not known yet")
	}

	opts := map[string]any{"model": str(p["model"]), "ctx": ctx, "node": node, "device_mib": willTake}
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
		notes = append(notes, fmt.Sprintf("needs_mib not carried: device_mib %d is the Go plan's will_take", willTake))
	}

	src, err := scriptWithCL(settings)
	if err != nil {
		return nil, nil, err
	}
	body := map[string]any{"kind": "script", "stage": "test", "script": src, "options": opts,
		"engines":     map[string]any{"llama": build},
		"description": fmt.Sprintf("Script twin of %s (single.star, llama build %s), made by the twin tool.", name, short(build))}
	for _, k := range []string{"ttl", "stall_timeout"} {
		if v, ok := p[k]; ok {
			body[k] = v
		}
	}
	return body, notes, nil
}

// scriptWithCL is single.star with its CL table set to the settings in force.
func scriptWithCL(settings map[string]any) (string, error) {
	src := profiles.Single
	i := strings.Index(src, "\nCL = {\n")
	if i < 0 {
		return "", fmt.Errorf("single.star has no CL table")
	}
	j := strings.Index(src[i+1:], "\n}\n")
	if j < 0 {
		return "", fmt.Errorf("single.star's CL table has no end")
	}
	var b strings.Builder
	b.WriteString("CL = {\n")
	for _, k := range clKeys {
		v, ok := settings[k]
		if !ok {
			return "", refuse("setting %s is not in GET /api/config/settings", k)
		}
		switch x := v.(type) {
		case bool:
			if x {
				fmt.Fprintf(&b, "    %q: True,\n", k)
			} else {
				fmt.Fprintf(&b, "    %q: False,\n", k)
			}
		default:
			n, ok := num(x)
			if !ok {
				return "", refuse("setting %s is %v, not a whole number", k, v)
			}
			fmt.Fprintf(&b, "    %q: %d,\n", k, n)
		}
	}
	b.WriteString("}")
	return src[:i+1] + b.String() + src[i+1+j+2:], nil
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
func Make(ctx context.Context, c *Client, names []string, build string, timeouts map[string]int64, apply bool) (*MakeOut, error) {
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
		res, err := makeOne(ctx, c, ex, settings, name, build, timeouts[name])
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

func makeOne(ctx context.Context, c *Client, ex *Export, settings map[string]any, name, build string, timeoutS int64) (madeTwin, error) {
	p, ok := ex.Profiles[name]
	if !ok {
		return madeTwin{}, refuse("no profile %s", name)
	}
	if _, swapped := ex.Profiles[name+LlamaSuffix]; swapped || str(p["kind"]) == "script" {
		return madeTwin{}, refuse("%s is already swapped (it is kind %s; %s%s exists: %v)", name, kindOf(p), name, LlamaSuffix, swapped)
	}
	old, exists := ex.Profiles[name+TwinSuffix]
	if build == "" && exists {
		build = str(obj(old["engines"])["llama"])
	}
	if build == "" {
		return madeTwin{}, refuse("--build is required: the twin pins the llama engine build")
	}
	plan, err := c.Plan(ctx, name)
	if err != nil {
		return madeTwin{}, fmt.Errorf("plan of %s: %w", name, err)
	}
	body, notes, err := twinBody(name, p, plan, settings, build, timeoutS)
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
