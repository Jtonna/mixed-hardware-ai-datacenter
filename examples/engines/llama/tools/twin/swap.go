package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"go.starlark.net/syntax"
)

// LearnedNeedFunc is the library function a twin's script calls to size
// its needs from what its loads measured (step R5, the measurement store;
// not in the library yet). A twin whose needs are the static figures make
// copied never raises them: after the swap nothing learns, and a role
// killed for memory on a shared-memory node would fail the same way at
// every load. So swap refuses a twin with a role on a shared-memory node
// unless its script loads this function, or --accept-static-needs names
// that profile (only with the release reviewer's agreement for it: the
// agreement is per profile, never for a batch).
const LearnedNeedFunc = "learned_need"

// libraryModule is the module a twin's script loads the library from.
const libraryModule = "@llama//llama.star"

// usesLearnedNeeds reports whether a twin's script loads LearnedNeedFunc
// from the library: a load statement of the parsed script, so a comment
// or a string that merely mentions it does not count. A script that does
// not parse does not.
func usesLearnedNeeds(src string) bool {
	f, err := (&syntax.FileOptions{Set: true, TopLevelControl: true}).Parse("twin.star", src, 0)
	if err != nil {
		return false
	}
	for _, st := range f.Stmts {
		if ld, ok := st.(*syntax.LoadStmt); ok && ld.ModuleName() == libraryModule {
			for _, id := range ld.From {
				if id.Name == LearnedNeedFunc {
					return true
				}
			}
		}
	}
	return false
}

// sharedNodes are the nodes of a plan's memory rows whose device memory is
// system memory; ok is false when the plan has no rows.
func sharedNodes(plan map[string]any) (out []string, ok bool) {
	rows := list(obj(plan["memory"])["nodes"])
	for _, r := range rows {
		if obj(r)["shared"] == true {
			out = append(out, str(obj(r)["id"]))
		}
	}
	return out, len(rows) > 0
}

// The fields that belong to a profile's name, not to its body: at a swap
// they stay with the name.
var nameFields = []string{"aliases", "display_name", "description"}

// SwapResult is what swap or unswap says about one profile.
type SwapResult struct {
	Profile string   `json:"profile"`
	Action  string   `json:"action"` // swap, unswap, refused
	Refused string   `json:"refused,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	// Learned: the twin needs more than Go by what its model test's load
	// taught it (learned.go).
	Learned string `json:"learned,omitempty"`
	// Warnings are what the operator should know before the import (--model-test).
	Warnings []string `json:"warnings,omitempty"`
}

// SwapOut is the swap or unswap subcommand's answer.
type SwapOut struct {
	Revision    int64         `json:"revision_read"`
	Profiles    []SwapResult  `json:"profiles"`
	Import      *ImportResult `json:"import,omitempty"`
	NewRevision int64         `json:"new_revision,omitempty"`
	Applied     bool          `json:"applied"`
}

// swapped is P's three names after a swap: P runs the twin's body with
// P's stage and name fields, P--llama keeps the old body at stage test,
// P--script is gone.
func swapped(p, twin map[string]any) (newP, llama map[string]any) {
	newP = maps.Clone(twin)
	llama = maps.Clone(p)
	moveNameFields(newP, p)
	setStage(newP, p["stage"])
	for _, f := range nameFields[:2] {
		delete(llama, f)
	}
	llama["stage"] = "test"
	return newP, llama
}

// unswapped reverses swapped: P (now the script) back to P--script at
// stage test, P--llama back to P. The twin's description is made again
// from its body, as make wrote it (scriptName).
func unswapped(p, llama map[string]any, name string) (newP, twin map[string]any) {
	newP = maps.Clone(llama)
	twin = maps.Clone(p)
	moveNameFields(newP, p)
	setStage(newP, p["stage"])
	for _, f := range nameFields[:2] {
		delete(twin, f)
	}
	twin["description"] = twinDescription(name, scriptName(obj(p["options"])), str(obj(p["engines"])["llama"])) + " Back at stage test after twin unswap."
	twin["stage"] = "test"
	return newP, twin
}

func moveNameFields(to, from map[string]any) {
	for _, f := range nameFields {
		delete(to, f)
		if v, ok := from[f]; ok {
			to[f] = v
		}
	}
}

func setStage(p map[string]any, stage any) {
	if s := str(stage); s != "" {
		p["stage"] = s
	} else {
		delete(p, "stage")
	}
}

// Swap swaps (or with undo, unswaps) the names of every profile in one
// config import. A swap needs a passing record line per profile, made on
// the bodies in force now, and a plan comparison run again just before
// the import, on the same revision, with no difference: Go's figures may
// have moved since the record (a higher learned need), and the twin's
// static figures would not follow. Neither runs while any of P, P--script
// or P--llama is loaded, loading or queued: the import renames them under
// the scheduler's feet. Nothing is unloaded to make room for a swap. The
// swap takes effect at P's next load: an instance keeps the body it
// started with.
//
// With a model test file (--model-test) in place of the record, a profile
// needs a passed model test of its model file and llama build instead of
// its own six proofs, and every check that needs no load is made for each:
// modelTests.covers here, and the plans, the settings table, the library
// and the launch in the recheck. No flag lifts any of them.
func Swap(ctx context.Context, c *Client, names []string, recordFile, modelTestFile string, undo, apply bool, acceptStatic []string) (*SwapOut, error) {
	if err := batchSize(names); err != nil {
		return nil, err
	}
	for _, a := range acceptStatic {
		if undo || !slices.Contains(names, a) {
			return nil, fmt.Errorf("--accept-static-needs names %s, which this swap does not take: name only profiles of --profiles, each with the release reviewer's agreement", a)
		}
	}
	var recs map[string]Record
	var mts *modelTests
	switch {
	case undo && modelTestFile != "":
		return nil, fmt.Errorf("unswap takes no --model-test: it needs no proof")
	case undo:
	case recordFile != "" && modelTestFile != "":
		return nil, fmt.Errorf("give --record or --model-test, not both")
	case modelTestFile != "":
		if len(acceptStatic) > 0 {
			return nil, fmt.Errorf("--accept-static-needs does not go with --model-test: prove that profile with twin record")
		}
		tests, err := readModelTests(modelTestFile)
		if err != nil {
			return nil, err
		}
		eng, err := c.Engines(ctx, "llama")
		if err != nil {
			return nil, err
		}
		platforms, err := c.Platforms(ctx)
		if err != nil {
			return nil, err
		}
		mts = &modelTests{file: modelTestFile, tests: tests, eng: eng, platforms: platforms}
	default:
		if recordFile == "" {
			return nil, fmt.Errorf("--record is required: a swap needs each profile's passing proof record (or --model-test: a passed model test of its model file)")
		}
		var err error
		if recs, err = latestRecords(recordFile); err != nil {
			return nil, err
		}
	}
	var cfg *Config // a swap also reads the settings, of the same revision
	if undo {
		ex, err := c.Export(ctx)
		if err != nil {
			return nil, err
		}
		cfg = &Config{Export: ex}
	} else {
		var err error
		if cfg, err = c.ConfigNow(ctx); err != nil {
			return nil, err
		}
	}
	ex := cfg.Export
	out := &SwapOut{Revision: ex.Revision}
	next := cloneProfiles(ex.Profiles)
	refusedAny := false
	for _, n := range names {
		r := SwapResult{Profile: n}
		var err error
		if undo {
			err = unswapOne(ex, next, n)
			r.Action = "unswap"
		} else {
			if mts == nil {
				err = swapOne(ex, next, n, recs)
			} else if err = swappable(ex, n); err == nil {
				var mt *ModelTest
				var node string
				if mt, node, err = mts.covers(ctx, c, cfg, n); err == nil {
					swapNames(ex, next, n)
					r.Notes = append(r.Notes, fmt.Sprintf("model test of %s at %s: %s on llama build %s, node %s, platform %s",
						mt.Twin, mt.At, mt.Model.File, mt.Build, strings.Join(mt.Nodes, ", "), mt.Platform))
					r.Warnings = append(r.Warnings, swapWarnings(n, cfg.Profiles[n+TwinSuffix], mt, node, mts.platforms)...)
				}
				if rf := (refusal{}); err != nil && !errors.As(err, &rf) {
					return nil, err
				}
			}
			if err == nil {
				err = splitPeaksGate(cfg, n)
			}
			if err == nil {
				err = staticNeedsGate(ctx, c, ex, n, slices.Contains(acceptStatic, n), &r)
			}
			r.Action = "swap"
		}
		if err != nil {
			r.Action, r.Refused, refusedAny = "refused", err.Error(), true
		}
		out.Profiles = append(out.Profiles, r)
	}
	if !refusedAny {
		var err error
		refusedAny, err = recheck(ctx, c, ex.Revision, names, undo, mts, out)
		if err != nil {
			return nil, err
		}
	}
	if refusedAny {
		return out, nil
	}
	verb := "swap"
	if undo {
		verb = "unswap"
	}
	body := ex.Body(next, fmt.Sprintf("twin %s: %s", verb, strings.Join(names, ", ")))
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

// recheck runs the last checks of a swap or unswap, just before its
// import, into out's results: none of the three names loaded, loading or
// queued, and (swap) the plans compared again on the revision read, equal.
// An unswap reports the plan comparison in its notes but goes ahead: a
// difference there is a reason to unswap, not to keep the twin. The import
// is guarded by If-Match on the configuration revision, not on the
// status: a load or queue entry of one of the names that lands between
// this status read and the import still meets the renamed profiles (its
// queue entries fail). Run swaps at a quiet moment.
// mts (nil on a swap with --record): the planned command lines are compared
// too, and what a model test taught its twin is accepted.
func recheck(ctx context.Context, c *Client, rev int64, names []string, undo bool, mts *modelTests, out *SwapOut) (refused bool, err error) {
	st, err := c.Status(ctx)
	if err != nil {
		return false, err
	}
	for i, n := range names {
		r := &out.Profiles[i]
		for _, x := range []string{n, n + TwinSuffix, n + LlamaSuffix} {
			if in := instanceOf(st, x); in != nil {
				r.Action, r.Refused, refused = "refused", fmt.Sprintf("%s is %s: swap and unswap run only while none of %s, %s%s, %s%s is loaded, loading or queued (the tool never unloads to make room)", x, str(in["state"]), n, n, TwinSuffix, n, LlamaSuffix), true
				break
			}
			if queued(st, x) {
				r.Action, r.Refused, refused = "refused", fmt.Sprintf("%s is queued: swap and unswap wait for its queue entries to finish", x), true
				break
			}
		}
	}
	if refused {
		return true, nil
	}
	var tests []ModelTest
	if mts != nil {
		tests = mts.tests
	}
	po, err := comparedPlans(ctx, c, names, mts != nil, tests)
	if err != nil {
		if undo {
			for i := range out.Profiles {
				out.Profiles[i].Notes = append(out.Profiles[i].Notes, "plan comparison not run: "+err.Error())
			}
			return false, nil
		}
		return false, err
	}
	for i, pc := range po.Profiles {
		r := &out.Profiles[i]
		switch {
		case po.Revision != rev && !undo:
			r.Action, r.Refused, refused = "refused", fmt.Sprintf("the configuration moved from revision %d to %d during the swap: run it again", rev, po.Revision), true
		case pc.Equal:
			r.Notes = append(r.Notes, fmt.Sprintf("plans compared again on revision %d: %d fields equal", po.Revision, pc.Compared))
			for _, x := range pc.Notes {
				if strings.HasPrefix(x, "learned need accepted") {
					r.Learned = x
				}
				if strings.Contains(x, reservedMore) {
					r.Notes = append(r.Notes, x)
				}
			}
			if t := newestTest(tests, pc.Profile+TwinSuffix); r.Learned != "" && (t == nil || !t.Pass) {
				r.Action, r.Refused, refused = "refused", fmt.Sprintf("%s%s needs more than Go by what its own test load taught it, and its own newest model test did not pass (another profile's test does not count here): run twin test %s", pc.Profile, TwinSuffix, pc.Profile), true
			}
		case undo:
			r.Notes = append(r.Notes, fmt.Sprintf("plans of %s and %s differ in %d field(s): %s", pc.Go, pc.Twin, len(pc.Differences), planFields(pc)))
		default:
			r.Action, r.Refused, refused = "refused", fmt.Sprintf("the plans of %s and %s differ now (%s): Go's figures moved since the record; make the twin again and prove it", pc.Go, pc.Twin, planFields(pc)), true
		}
	}
	return refused, nil
}

func planFields(pc PlanCompare) string {
	var f []string
	for _, d := range pc.Differences {
		f = append(f, fmt.Sprintf("%s %v vs %v", d.Field, d.Go, d.Twin))
	}
	return strings.Join(f, "; ")
}

// fillReserveKey is the setting that makes Go raise a reservation to the
// peaks observed on its nodes (reserve.go reserveOn), when above 0.
const fillReserveKey = "fill_reserve_kib_per_token"

// splitPeaksGate refuses the swap of n when its twin is a split and the
// fill reserve is on. Go then raises each node's reservation to an observed
// peak; split.star has no code for that, so the twin would keep its copied
// figures. No flag lifts it (--accept-static-needs is about another gap):
// it goes when split.star follows peaks as single.star does. The reserve
// is on when the setting in effect for a script (engine_settings.llama
// over the cluster's) is above 0, and also when the cluster's own is: Go
// reads that one and no engine setting. group-split.star follows peaks for
// every part, so its twins pass, but only with the script make writes.
func splitPeaksGate(cfg *Config, n string) error {
	if isGroupSplit(str(cfg.Profiles[n+TwinSuffix]["script"])) {
		return nil
	}
	opts := obj(cfg.Profiles[n+TwinSuffix]["options"])
	weights, _ := twinWeights(opts)
	if _, node1 := opts["node_1"]; !node1 && len(weights) == 0 {
		return nil
	}
	for _, x := range []struct {
		where string
		m     map[string]any
		must  bool
	}{{"the cluster settings", cfg.Settings, true}, {"engine_settings.llama", cfg.EngineSettings, false}} {
		v, ok := x.m[fillReserveKey]
		if !ok && !x.must {
			continue
		}
		kib, whole := num(v)
		if !whole {
			return fmt.Errorf("%s in %s is not a whole number (%v): cannot tell whether the split twin %s%s would keep up with Go's reservations", fillReserveKey, x.where, v, n, TwinSuffix)
		}
		if kib > 0 {
			return fmt.Errorf("%s%s is a split twin and the fill reserve is on (%s %d in %s): Go raises each node's reservation to its observed peaks, and split.star does not follow observed peaks, so the twin would reserve too little after one; no flag lifts this, keep %s on kind llama until split.star has the peak code",
				n, TwinSuffix, fillReserveKey, kib, x.where, n)
		}
	}
	return nil
}

// staticNeedsGate refuses the swap of n when its twin has a role on a
// shared-memory node and sizes its needs statically: its script does not
// load LearnedNeedFunc, or a role has no buffers_mib to check its load log
// against (learnsOnEveryRole).
func staticNeedsGate(ctx context.Context, c *Client, ex *Export, n string, accept bool, r *SwapResult) error {
	twin := ex.Profiles[n+TwinSuffix]
	missing := learnsOnEveryRole(twin)
	if missing == "" {
		return nil
	}
	plan, err := c.Plan(ctx, n)
	if err != nil {
		return fmt.Errorf("plan of %s: %w", n, err)
	}
	shared, ok := sharedNodes(plan)
	switch {
	case !ok:
		return fmt.Errorf("the Go plan of %s has no memory rows: cannot tell whether a role is on a shared-memory node", n)
	case len(shared) == 0:
		return nil
	case accept:
		r.Notes = append(r.Notes, fmt.Sprintf("static needs accepted for %s by name (--accept-static-needs %s) on shared-memory node(s) %s", n, n, strings.Join(shared, ", ")))
		return nil
	}
	return fmt.Errorf("%s%s has roles on shared-memory node(s) %s with static needs (%s): after the swap it keeps its copied figures, where Go plans with what its loads log (self-check) and, with the fill reserve on, the peaks its nodes give up, so a load that takes more than copied is reserved too little there; the twin must use the library's %s with buffers_mib on every role (make the twin again with this tool), or give --accept-static-needs %s (only with the release reviewer's agreement for this profile)",
		n, TwinSuffix, strings.Join(shared, ", "), missing, LearnedNeedFunc, n)
}

// learnsOnEveryRole says why a twin profile's needs are static ("" when they
// are not): its script does not load LearnedNeedFunc, or a node option
// (node, node_N) has no buffers_mib (buffers_mib_N) above 0. A group twin
// names no nodes and learns every part's need from the group's peaks.
func learnsOnEveryRole(twin map[string]any) string {
	if isGroupSplit(str(twin["script"])) {
		return ""
	}
	if !usesLearnedNeeds(str(twin["script"])) {
		return "the script does not load " + LearnedNeedFunc
	}
	opts := obj(twin["options"])
	var no []string
	nodes := 0
	for k := range opts {
		suffix, ok := strings.CutPrefix(k, "node")
		if !ok || (suffix != "" && !strings.HasPrefix(suffix, "_")) {
			continue
		}
		nodes++
		v := opts["buffers_mib"+suffix]
		if t, ok := v.(string); ok { // stored options are text
			v = json.Number(strings.TrimSpace(t))
		}
		if b, ok := num(v); !ok || b <= 0 {
			no = append(no, "buffers_mib"+suffix)
		}
	}
	if nodes == 0 {
		return "no node option, and its script is not this tool's group-split.star"
	}
	if len(no) == 0 {
		return ""
	}
	sort.Strings(no)
	return "no " + strings.Join(no, ", ")
}

// swappable refuses a name that is not a kind: llama profile with a twin.
func swappable(ex *Export, n string) error {
	p, ok := ex.Profiles[n]
	twin, tok := ex.Profiles[n+TwinSuffix]
	_, done := ex.Profiles[n+LlamaSuffix]
	switch {
	case !ok:
		return fmt.Errorf("no profile %s", n)
	case done || kindOf(p) == "script":
		return fmt.Errorf("%s is already swapped", n)
	case kindOf(p) != "llama":
		return fmt.Errorf("%s is kind %s, not llama", n, kindOf(p))
	case !tok || kindOf(twin) != "script":
		return fmt.Errorf("no kind: script twin %s%s", n, TwinSuffix)
	}
	return nil
}

// swapNames writes n's three names after the swap into next.
func swapNames(ex *Export, next map[string]map[string]any, n string) {
	next[n], next[n+LlamaSuffix] = swapped(ex.Profiles[n], ex.Profiles[n+TwinSuffix])
	delete(next, n+TwinSuffix)
}

func swapOne(ex *Export, next map[string]map[string]any, n string, recs map[string]Record) error {
	if err := swappable(ex, n); err != nil {
		return err
	}
	p, twin := ex.Profiles[n], ex.Profiles[n+TwinSuffix]
	r, ok := recs[n]
	switch {
	case !ok:
		return fmt.Errorf("the record has no line for %s", n)
	case !r.Pass:
		var open []string
		for _, pn := range proofNames {
			if r.Proofs[pn].Status != "pass" {
				open = append(open, pn+" "+r.Proofs[pn].Status)
			}
		}
		return fmt.Errorf("the newest record line of %s does not pass: %s", n, strings.Join(open, ", "))
	case r.ProfileSHA256 != bodyHash(p) || r.TwinSHA256 != bodyHash(twin):
		return fmt.Errorf("%s or its twin changed after the record line of %s: prove it again", n, r.At)
	}
	swapNames(ex, next, n)
	return nil
}

func unswapOne(ex *Export, next map[string]map[string]any, n string) error {
	p, ok := ex.Profiles[n]
	llama, lok := ex.Profiles[n+LlamaSuffix]
	_, twinThere := ex.Profiles[n+TwinSuffix]
	switch {
	case !ok || kindOf(p) != "script":
		return fmt.Errorf("%s is not a swapped profile (kind script)", n)
	case !lok || kindOf(llama) != "llama":
		return fmt.Errorf("no kind: llama %s%s to swap back", n, LlamaSuffix)
	case twinThere:
		return fmt.Errorf("%s%s exists: unswap would overwrite it", n, TwinSuffix)
	}
	newP, twin := unswapped(p, llama, n)
	next[n], next[n+TwinSuffix] = newP, twin
	delete(next, n+LlamaSuffix)
	return nil
}
