package main

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strings"
)

// LearnedNeedFunc is the library function a twin's script calls to size
// its needs from what its loads measured (step R5, the measurement store;
// not in the library yet). A twin whose needs are the static figures make
// copied never raises them: after the swap nothing learns, and a role
// killed for memory on a shared-memory node would fail the same way at
// every load. So swap refuses a twin with a role on a shared-memory node
// unless its script loads this function, or --accept-static-needs is
// given (only with the release reviewer's agreement).
const LearnedNeedFunc = "learned_need"

var loadsLearnedNeed = regexp.MustCompile(`load\(\s*"@llama//llama\.star"[^)]*"` + LearnedNeedFunc + `"`)

// usesLearnedNeeds reports whether a twin's script loads LearnedNeedFunc
// from the library.
func usesLearnedNeeds(src string) bool { return loadsLearnedNeed.MatchString(src) }

// sharedNodes are the machines of a Go plan whose roles need system
// memory: the nodes of its memory rows whose device memory is system
// memory, and the scheduler's machine when it hosts (host: server, RAM
// only); ok is false when the plan has no rows.
func sharedNodes(plan map[string]any) (out []string, ok bool) {
	if str(plan["host"]) == "server" {
		out = append(out, "the scheduler's machine (RAM only)")
	}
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
// stage test, P--llama back to P.
func unswapped(p, llama map[string]any, name string) (newP, twin map[string]any) {
	newP = maps.Clone(llama)
	twin = maps.Clone(p)
	moveNameFields(newP, p)
	setStage(newP, p["stage"])
	for _, f := range nameFields[:2] {
		delete(twin, f)
	}
	twin["description"] = fmt.Sprintf("Script twin of %s (single.star), back at stage test after twin unswap.", name)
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
func Swap(ctx context.Context, c *Client, names []string, recordFile string, undo, apply, acceptStatic bool) (*SwapOut, error) {
	if err := batchSize(names); err != nil {
		return nil, err
	}
	var recs map[string]Record
	if !undo {
		if recordFile == "" {
			return nil, fmt.Errorf("--record is required: a swap needs each profile's passing proof record")
		}
		var err error
		if recs, err = latestRecords(recordFile); err != nil {
			return nil, err
		}
	}
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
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
			err = swapOne(ex, next, n, recs)
			if err == nil {
				err = staticNeedsGate(ctx, c, ex, n, acceptStatic, &r)
			}
			r.Action = "swap"
		}
		if err != nil {
			r.Action, r.Refused, refusedAny = "refused", err.Error(), true
		}
		out.Profiles = append(out.Profiles, r)
	}
	if !refusedAny {
		refusedAny, err = recheck(ctx, c, ex.Revision, names, undo, out)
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
// difference there is a reason to unswap, not to keep the twin.
func recheck(ctx context.Context, c *Client, rev int64, names []string, undo bool, out *SwapOut) (refused bool, err error) {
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
	po, err := Plans(ctx, c, names)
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

// staticNeedsGate refuses the swap of n when its twin has a role on a
// shared-memory node and sizes its needs statically (LearnedNeedFunc).
func staticNeedsGate(ctx context.Context, c *Client, ex *Export, n string, accept bool, r *SwapResult) error {
	if usesLearnedNeeds(str(ex.Profiles[n+TwinSuffix]["script"])) {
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
		r.Notes = append(r.Notes, fmt.Sprintf("static needs accepted (--accept-static-needs) on %s", strings.Join(shared, ", ")))
		return nil
	}
	return fmt.Errorf("%s%s has roles needing system memory on %s with static needs: after the swap nothing learns a higher need, so a role killed for memory there would fail at every load; the twin's script must use the library's %s (step R5), or give --accept-static-needs (only with the release reviewer's agreement)",
		n, TwinSuffix, strings.Join(shared, ", "), LearnedNeedFunc)
}

func swapOne(ex *Export, next map[string]map[string]any, n string, recs map[string]Record) error {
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
	newP, llama := swapped(p, twin)
	next[n], next[n+LlamaSuffix] = newP, llama
	delete(next, n+TwinSuffix)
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
