package main

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// make --refresh: a twin's figures made again in place, for a llama build
// change. The twin is P--script before the swap and P after it (its kind:
// llama original then P--llama); either way its figures come from the Go
// original's plan, as make copies them, and only these change: the
// figures, the build they were made on and the pin. Anything else the
// tool would write differently (the script, the CL table, the model,
// the arguments) refuses the refresh: unswap, remove the twin and make
// it again, then prove and swap as at first.

// figureOption: the options a refresh rewrites (the figures, their build
// and digests; figures_for, which only measured figures have, goes).
// splitOption: of a group twin its weights too, always with
// the needs they were split for.
var figureOption = regexp.MustCompile(`^(device_mib(_[0-9]+)?|ram_mib(_[0-9]+)?|buffers_mib(_[0-9]+)?|buffers_device_mib(_[0-9]+)?|ckpt_family|ckpt_cell_mib|ckpt_unknown|figures_build|figures_digests|figures_for)$`)
var splitOption = regexp.MustCompile(`^weight_[0-9]+$`)

// figureSettings are the CL keys a profile script reads only to know what its
// figures hold for (llama.star figures_for): a refresh sets them with the
// figures. single.star plans with the last two, so there they are no such keys.
func figureSettings(script string) []string {
	keys := []string{"device_overhead_mib", "host_overhead_mib"}
	a, ok := cltable.WithoutTable(script)
	if b, _ := cltable.WithoutTable(profiles.Single); !ok || a != b {
		keys = append(keys, "fill_reserve_kib_per_token", "count_host_memory")
	}
	return keys
}

// refreshOne makes name's twin's figures again on in.Build.
func refreshOne(ctx context.Context, c *Client, ex *Export, settings map[string]any, eng Engines, name string, in MakeIn) (string, madeTwin, error) {
	goName, twinName := name, name+TwinSuffix
	p, ok := ex.Profiles[name]
	if !ok {
		return "", madeTwin{}, refuse("no profile %s", name)
	}
	if _, swapped := ex.Profiles[name+LlamaSuffix]; swapped && kindOf(p) == "script" {
		goName, twinName = name+LlamaSuffix, name
	}
	goP, twin := ex.Profiles[goName], ex.Profiles[twinName]
	switch {
	case kindOf(goP) != "llama":
		return "", madeTwin{}, refuse("%s is kind %s: a refresh copies the figures from the kind: llama original", goName, kindOf(goP))
	case twin == nil || kindOf(twin) != "script":
		return "", madeTwin{}, refuse("%s has no twin to refresh (%s): make it first", name, twinName)
	}
	opts := obj(twin["options"])
	if in.Build == "" {
		in.Build = str(obj(twin["engines"])["llama"])
	}
	if in.TimeoutS == 0 { // the twin's own, unless --ready-timeout gives one
		if v, ok := num(opts["ready_timeout_s"]); ok && str(goP["load_timeout"]) == "" {
			in.TimeoutS = v
		}
	}
	for _, k := range []string{"ram_mib", "ram_mib_1"} { // the twin's own, unless --host-ram gives one
		if v, ok := num(opts[k]); ok && in.HostRAM == 0 {
			in.HostRAM = v
		}
	}
	if v, ok := num(opts["n_layer"]); ok && in.NLayer < 0 {
		in.NLayer = v
	}
	if in.KeepSplit && isGroupSplit(str(twin["script"])) {
		ws, _ := twinWeights(opts)
		for _, w := range ws {
			in.Weights = append(in.Weights, int64(w))
		}
	}
	d, ok := eng.Builds[in.Build]
	if !ok || len(d) == 0 {
		return "", madeTwin{}, refuse("llama build %s is not in the engine store with programs (GET /api/engines): its figures cannot be recorded", in.Build)
	}
	if err := sameLibrary(ctx, c, in.Build); err != nil { // library.go
		return "", madeTwin{}, err
	}
	in.Digests = d
	plan, err := c.Plan(ctx, goName)
	if err != nil {
		return "", madeTwin{}, fmt.Errorf("plan of %s: %w", goName, err)
	}
	if err := projectedOn(goName, plan, in.Build); err != nil {
		return "", madeTwin{}, err
	}
	if in.Nodes, in.Runs, err = groupFacts(ctx, c, goP, plan); err != nil {
		return "", madeTwin{}, err
	}
	gen, notes, err := twinBody(name, goP, plan, settings, in)
	if err != nil {
		return "", madeTwin{}, err
	}
	now := refreshed(twin, gen, name)
	if what := otherChanges(gen, now); len(what) > 0 {
		return "", madeTwin{}, refuse("a refresh changes only the figures, their build and the pin; %s would change too (%s): unswap if swapped, remove %s%s and make it again",
			strings.Join(what, ", "), twinName, name, TwinSuffix)
	}
	if sameBody(twin, now) {
		return twinName, madeTwin{action: "unchanged", body: now, notes: notes}, nil
	}
	return twinName, madeTwin{action: "refresh", body: now, notes: notes}, nil
}

// refreshed is twin with gen's figures, their build and the pin; a
// description the tool wrote names the new build.
func refreshed(twin, gen map[string]any, name string) map[string]any {
	now := maps.Clone(twin)
	opts := maps.Clone(obj(twin["options"]))
	group := isGroupSplit(str(twin["script"]))
	figure := func(k string) bool { return figureOption.MatchString(k) || group && splitOption.MatchString(k) }
	for k := range opts {
		if figure(k) {
			delete(opts, k)
		}
	}
	for k, v := range obj(gen["options"]) {
		if figure(k) {
			opts[k] = v
		}
	}
	now["options"] = opts
	if a, b := str(twin["script"]), str(gen["script"]); cltable.SameBut(a, b, figureSettings(a)) {
		now["script"] = b
	}
	engines := maps.Clone(obj(twin["engines"]))
	if engines == nil {
		engines = map[string]any{}
	}
	engines["llama"] = obj(gen["engines"])["llama"]
	now["engines"] = engines
	old := str(obj(twin["engines"])["llama"])
	if str(twin["description"]) == twinDescription(name, scriptName(obj(twin["options"])), old)+" Made by the twin tool." {
		now["description"] = gen["description"]
	}
	return now
}

// otherChanges names what the tool would write differently from now, past
// the figures and the pin: the keys of the body make writes (but its
// stage and description, which belong to the name after a swap) and every
// option.
func otherChanges(gen, now map[string]any) []string {
	var out []string
	for _, k := range []string{"kind", "script", "ttl", "stall_timeout", "engines"} {
		if fmt.Sprint(canon(gen[k])) != fmt.Sprint(canon(now[k])) {
			out = append(out, k)
		}
	}
	g, n := obj(canon(gen["options"])), obj(canon(now["options"]))
	keys := map[string]bool{}
	for k := range g {
		keys[k] = true
	}
	for k := range n {
		keys[k] = true
	}
	var opts []string
	for k := range keys {
		if fmt.Sprint(g[k]) != fmt.Sprint(n[k]) {
			opts = append(opts, "option "+k)
		}
	}
	sort.Strings(opts)
	return append(out, opts...)
}
