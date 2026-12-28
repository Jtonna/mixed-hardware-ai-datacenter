package main

import (
	"context"
	"fmt"
	"maps"
	"strings"
)

// The fields that belong to a profile's name, not to its body: at a swap
// they stay with the name.
var nameFields = []string{"aliases", "display_name", "description"}

// SwapResult is what swap or unswap says about one profile.
type SwapResult struct {
	Profile string `json:"profile"`
	Action  string `json:"action"` // swap, unswap, refused
	Refused string `json:"refused,omitempty"`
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
// the bodies in force now.
func Swap(ctx context.Context, c *Client, names []string, recordFile string, undo, apply bool) (*SwapOut, error) {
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
			r.Action = "swap"
		}
		if err != nil {
			r.Action, r.Refused, refusedAny = "refused", err.Error(), true
		}
		out.Profiles = append(out.Profiles, r)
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
