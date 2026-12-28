package script

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// fleet.place: the scheduler's own placer, asked from a script.
//
// The script says what it needs: a total in MiB (or a table of totals by
// node count), whether that is measured or an estimate, what every chosen
// node pays besides its share, and how it may be placed (forced nodes, a
// node count, tiers, eviction). The scheduler answers with the nodes in
// device order, each with its budget and its steady share. Which nodes are
// free, what may be evicted, each node's budget and the fleet's own rules
// (the free-figure tolerance, the shared-memory node margins, tight fits)
// are the scheduler's: the script never passes them. Nothing here is one
// engine's: an engine's own tuned figures (a pool limit, a minimum share, a
// runtime cost per device) are parameters its library passes. The answer
// comes from a copy of the facts taken with the node facts, so the same run
// always gets the same answer.

// PlaceRequest is one fleet.place call as the host sees it.
type PlaceRequest struct {
	// NeedMiB is the total the placement must hold. ByCount, when set, is
	// the total for a placement of n nodes at index n (index 0 unused); it
	// replaces NeedMiB for that many nodes.
	NeedMiB int64
	ByCount []int64
	// MarginPermille nil: the need is measured (the budgets' sum must
	// reach it). Set: the need is an estimate, raised by this margin, and
	// the fleet's estimate margins apply on shared-memory nodes.
	MarginPermille *int64
	// PerNodeMiB is what running on a node costs besides its share of an
	// estimated need (taken off every chosen node's budget; a measured
	// need already contains it).
	PerNodeMiB int64
	// ReserveMiB is kept free on every chosen node besides its share, for
	// measured and estimated needs alike (growth while the load runs).
	ReserveMiB int64
	// MinShareMiB: a node whose share would be below this is not used.
	MinShareMiB int64
	// Nodes forces the placement: exactly these nodes (names or ids, as
	// written), in this order, with no fit check.
	Nodes []string
	// MinNodes and MaxNodes bound an automatic placement's size (0: no
	// bound).
	MinNodes, MaxNodes int
	// Tiers, when set, are the only tiers (NodeFacts.Tier) a node may be in.
	Tiers []string
	// Exclude lists node ids the placement must leave out.
	Exclude []string
	// Evict: when the free nodes give no placement, also place on nodes
	// that one of Potluck's instances holds and that may be evicted for
	// this load; their instances are the victims.
	Evict bool
	// Among nodes the scheduler counts as equal (their free figures within
	// the fleet's tolerance), first those whose last ready load read the
	// catalog file PreferLastLoaded (its pages are likely still cached),
	// then the nodes in Prefer, then by name.
	PreferLastLoaded string
	Prefer           []string
}

// PlacedNode is one node of a placement.
type PlacedNode struct {
	ID        string `json:"id"`
	BudgetMiB int64  `json:"budget_mib"`
	// SplitMiB is the node's share in the steady split (the placer keeps
	// near-equal nodes at one figure, so a split stays the same while free
	// memory moves a little), 0 when the placement keeps none: the shares
	// are then the budgets.
	SplitMiB int64 `json:"split_mib"`
}

// Placement reasons (PlaceResult.Reason).
const (
	PlaceNoFit             = "no_fit"
	PlaceExceedsCapacity   = "exceeds_capacity"
	PlaceForcedUnavailable = "forced_unavailable"
	PlaceInvalid           = "invalid"
)

// PlaceResult is the scheduler's answer to a PlaceRequest. OK with Nodes,
// or not OK with Reason and Message.
type PlaceResult struct {
	OK          bool         `json:"ok"`
	Nodes       []PlacedNode `json:"nodes"`
	Victims     []string     `json:"victims"`
	Reason      string       `json:"reason"`
	Message     string       `json:"message"`
	NeedMiB     int64        `json:"need_mib"`
	RequiredMiB int64        `json:"required_mib"`
	CapacityMiB int64        `json:"capacity_mib"`
	MaxNodes    int          `json:"max_nodes"`
	Missing     []string     `json:"missing"`
}

// Placer is implemented by a Host that can place (the scheduler's). A host
// without it answers fleet.place with an error.
// The run's context is passed: the search ends when the script's deadline
// does.
type Placer interface {
	Place(ctx context.Context, req PlaceRequest) (PlaceResult, error)
}

// maxCount is the largest node count a need table may name (a forced
// placement may be that large).
const maxCount = 64

// MaxPlacePool is the most nodes an automatic placement may take (count,
// min_nodes, max_nodes; also the bound when max_nodes is left out). The
// search is over C(nodes, pool) sets: this bounds its cost on any fleet,
// and the script's deadline ends it in any case.
const MaxPlacePool = 8

// MaxPlaceCalls is the most fleet.place calls one run may make.
const MaxPlaceCalls = 64

// Bounds on every figure fleet.place takes: far above any machine, and low
// enough that no sum or product the placer forms can overflow (64 nodes of
// MaxPlaceMiB each, a need raised by MaxPlaceMarginPermille). A figure
// above them is refused, never wrapped.
const (
	MaxPlaceMiB            = 1 << 32 // 4 PiB
	MaxPlaceMarginPermille = 100_000 // a margin of 100 times the need
)

// Check refuses a request whose figures are out of bounds, or that passes
// an argument the placement would not use. fleet.place
// checks every call; the host checks again (it may be called without the
// builtin).
func (q PlaceRequest) Check() error {
	figure := func(name string, v int64) error {
		if v < 0 || v > MaxPlaceMiB {
			return invalidf("fleet.place: %s must be 0 to %d MiB, got %d", name, int64(MaxPlaceMiB), v)
		}
		return nil
	}
	for _, f := range []struct {
		name string
		v    int64
	}{{"need_mib", q.NeedMiB}, {"per_node_mib", q.PerNodeMiB}, {"reserve_mib", q.ReserveMiB}, {"min_share_mib", q.MinShareMiB}} {
		if err := figure(f.name, f.v); err != nil {
			return err
		}
	}
	if len(q.ByCount) > maxCount+1 {
		return invalidf("fleet.place: need_mib table names more than %d nodes", maxCount)
	}
	for c, v := range q.ByCount {
		if err := figure(fmt.Sprintf("need_mib[%d]", c), v); err != nil {
			return err
		}
	}
	if m := q.MarginPermille; m != nil && (*m < 0 || *m > MaxPlaceMarginPermille) {
		return invalidf("fleet.place: margin_permille must be 0 to %d, got %d", MaxPlaceMarginPermille, *m)
	}
	if q.MinNodes < 0 || q.MinNodes > MaxPlacePool || q.MaxNodes < 0 || q.MaxNodes > MaxPlacePool {
		return invalidf("fleet.place: count, min_nodes and max_nodes must be 0 to %d, got min_nodes %d, max_nodes %d", MaxPlacePool, q.MinNodes, q.MaxNodes)
	}
	return q.unused()
}

func (r *run) fleetPlace(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	pl, ok := r.host.(Placer)
	if !ok {
		return nil, invalidf("fleet.place is not available here (this host has no placer)")
	}
	var need starlark.Value
	var marginV, perNodeV, reserveV, minShareV, nodesV, countV, minV, maxV, tiersV, exclV, lastV, preferV starlark.Value
	evict := true
	if err := starlark.UnpackArgs(b.Name(), args, kwargs,
		"need_mib", &need, "margin_permille?", &marginV, "per_node_mib?", &perNodeV, "reserve_mib?", &reserveV,
		"min_share_mib?", &minShareV, "nodes?", &nodesV, "count?", &countV, "min_nodes?", &minV, "max_nodes?", &maxV,
		"tiers?", &tiersV, "exclude?", &exclV, "evict?", &evict, "prefer_last_loaded?", &lastV, "prefer?", &preferV); err != nil {
		return nil, invalidf("%v", err)
	}
	req := PlaceRequest{Evict: evict}
	var err error
	if req.NeedMiB, req.ByCount, err = needOf(need); err != nil {
		return nil, err
	}
	if marginV != nil && marginV != starlark.None {
		v, err := nonNeg("margin_permille", marginV)
		if err != nil {
			return nil, err
		}
		req.MarginPermille = &v
	}
	if req.PerNodeMiB, err = optNonNeg("per_node_mib", perNodeV); err != nil {
		return nil, err
	}
	if req.ReserveMiB, err = optNonNeg("reserve_mib", reserveV); err != nil {
		return nil, err
	}
	if req.MinShareMiB, err = optNonNeg("min_share_mib", minShareV); err != nil {
		return nil, err
	}
	if req.Nodes, err = r.nodeNames("nodes", nodesV); err != nil {
		return nil, err
	}
	for i, s := range req.Nodes {
		// a name the script sees resolves by its rule (fleet.node), as
		// exclude and prefer do; a node that takes no new load now ends the
		// run as naming it does (not_now: the request waits, or is refused
		// for a state that does not pass by itself); any other is passed as
		// written and the scheduler reports it missing
		n, err := r.lookupNode("fleet.place: nodes", s)
		var ne *notNowError
		switch {
		case err == nil:
			req.Nodes[i] = n.f.ID
		case errors.As(err, &ne):
			return nil, err
		}
	}
	count, err := optNonNeg("count", countV)
	if err != nil {
		return nil, err
	}
	minN, err := optNonNeg("min_nodes", minV)
	if err != nil {
		return nil, err
	}
	maxN, err := optNonNeg("max_nodes", maxV)
	if err != nil {
		return nil, err
	}
	if count > 0 {
		if minN > 0 || maxN > 0 {
			return nil, invalidf("fleet.place: count sets both bounds; leave min_nodes and max_nodes out")
		}
		minN, maxN = count, count
	}
	if maxN > 0 && minN > maxN {
		return nil, invalidf("fleet.place: min_nodes %d is above max_nodes %d", minN, maxN)
	}
	req.MinNodes, req.MaxNodes = int(minN), int(maxN)
	if len(req.Nodes) > 0 && (req.MinNodes > 0 || req.MaxNodes > 0 || exclV != nil && exclV != starlark.None) {
		return nil, invalidf("fleet.place: nodes= forces the placement; count, min_nodes, max_nodes and exclude are for an automatic one")
	}
	tiers, err := strOrList("tiers", tiersV)
	if err != nil {
		return nil, invalidf("fleet.place: tiers must be a string or a list of strings")
	}
	req.Tiers = sortedKeys(tiers)
	if req.Exclude, err = r.nodeIDs("exclude", exclV); err != nil {
		return nil, err
	}
	if lastV != nil && lastV != starlark.None {
		switch w := lastV.(type) {
		case *fileValue:
			req.PreferLastLoaded = w.rel
		case starlark.String:
			req.PreferLastLoaded = string(w)
		default:
			return nil, invalidf("fleet.place: prefer_last_loaded must be a file (files.path) or a string, got %s", lastV.Type())
		}
	}
	if req.Prefer, err = r.nodeIDs("prefer", preferV); err != nil {
		return nil, err
	}
	if err := req.Check(); err != nil {
		return nil, err
	}
	res, err := pl.Place(r.ctx, req)
	if err != nil {
		return nil, invalidf("fleet.place: %v", err)
	}
	return r.placementValue(res), nil
}

// unused refuses an argument the placement would not use, so nothing a
// script passes is silently ignored (review M6).
func (q PlaceRequest) unused() error {
	if q.PerNodeMiB > 0 && q.MarginPermille == nil {
		return invalidf("fleet.place: per_node_mib is for an estimate (margin_permille set); a measured need already contains what a node costs, so pass the measured total alone")
	}
	if len(q.Nodes) == 0 {
		return nil
	}
	for _, a := range []struct {
		name string
		set  bool
	}{{"per_node_mib", q.PerNodeMiB > 0}, {"reserve_mib", q.ReserveMiB > 0},
		{"prefer_last_loaded", q.PreferLastLoaded != ""}, {"prefer", len(q.Prefer) > 0}} {
		if a.set {
			// tiers and min_share_mib do apply: a forced node outside them
			// is missing
			return invalidf("fleet.place: nodes= forces the placement in the order given, with no fit check; %s is for an automatic one", a.name)
		}
	}
	return nil
}

// needOf unpacks need_mib: an int, or a dict of node count to int (the
// table). A count between two entries takes the entry below it; a count
// below the smallest entry takes the smallest; above the largest, the
// largest (the returned total).
func needOf(v starlark.Value) (int64, []int64, error) {
	d, ok := v.(*starlark.Dict)
	if !ok {
		n, err := nonNeg("need_mib", v)
		return n, nil, err
	}
	if d.Len() == 0 {
		return 0, nil, invalidf("fleet.place: need_mib is an empty table")
	}
	at := map[int]int64{}
	low, top := maxCount+1, 0
	for _, k := range d.Keys() {
		c, err := starlark.AsInt32(k)
		if _, isInt := k.(starlark.Int); !isInt || err != nil || c < 1 || c > maxCount {
			return 0, nil, invalidf("fleet.place: need_mib keys are node counts 1 to %d, got %s", maxCount, k.String())
		}
		val, _, _ := d.Get(k)
		n, err := nonNeg(fmt.Sprintf("need_mib[%d]", c), val)
		if err != nil {
			return 0, nil, err
		}
		at[c] = n
		low, top = min(low, c), max(top, c)
	}
	table := make([]int64, top+1)
	cur := at[low]
	for c := 1; c <= top; c++ {
		if n, ok := at[c]; ok {
			cur = n
		}
		table[c] = cur
	}
	return table[top], table, nil
}

// placementValue is the frozen struct a script gets back.
func (r *run) placementValue(res PlaceResult) starlark.Value {
	byID := map[string]*nodeValue{}
	for _, n := range r.nodes {
		byID[n.f.ID] = n
	}
	nodes := make([]starlark.Value, len(res.Nodes))
	for i, pn := range res.Nodes {
		var nv starlark.Value = starlark.None
		if n, ok := byID[pn.ID]; ok {
			nv = n
		}
		nodes[i] = starlarkstruct.FromStringDict(starlark.String("placed_node"), starlark.StringDict{
			"node":       nv,
			"id":         starlark.String(pn.ID),
			"budget_mib": starlark.MakeInt64(pn.BudgetMiB),
			"split_mib":  starlark.MakeInt64(pn.SplitMiB),
		})
	}
	v := starlarkstruct.FromStringDict(starlark.String("placement"), starlark.StringDict{
		"ok":           starlark.Bool(res.OK),
		"nodes":        starlark.NewList(nodes),
		"victims":      strList(res.Victims),
		"reason":       starlark.String(res.Reason),
		"message":      starlark.String(res.Message),
		"need_mib":     starlark.MakeInt64(res.NeedMiB),
		"required_mib": starlark.MakeInt64(res.RequiredMiB),
		"capacity_mib": starlark.MakeInt64(res.CapacityMiB),
		"max_nodes":    starlark.MakeInt(res.MaxNodes),
		"missing":      strList(res.Missing),
	})
	v.Freeze()
	return v
}

func nonNeg(name string, v starlark.Value) (int64, error) {
	n, err := toInt64("fleet.place", name, v)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, invalidf("fleet.place: %s must not be negative, got %d", name, n)
	}
	return n, nil
}

func optNonNeg(name string, v starlark.Value) (int64, error) {
	if v == nil || v == starlark.None {
		return 0, nil
	}
	return nonNeg(name, v)
}

// nodeNames unpacks None or a list of nodes and node names or ids, kept as
// written (a forced node may be one the script does not see: offline or
// paused; the scheduler then reports it missing).
func (r *run) nodeNames(name string, v starlark.Value) ([]string, error) {
	if v == nil || v == starlark.None {
		return nil, nil
	}
	it, ok := v.(starlark.Iterable)
	if !ok || v.Type() == "string" || v.Type() == "dict" {
		return nil, invalidf("fleet.place: %s must be a list of nodes or node names, got %s", name, v.Type())
	}
	var out []string
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for i := 0; iter.Next(&x); i++ {
		switch n := x.(type) {
		case *nodeValue:
			out = append(out, n.f.ID)
		case starlark.String:
			if n == "" {
				return nil, invalidf("fleet.place: %s[%d] is empty", name, i)
			}
			out = append(out, string(n))
		default:
			return nil, invalidf("fleet.place: %s[%d] must be a node or a node name, got %s", name, i, x.Type())
		}
	}
	if len(out) == 0 {
		return nil, invalidf("fleet.place: %s is empty; leave it out for an automatic placement", name)
	}
	return out, nil
}

// nodeIDs is nodeNames for nodes the script sees: each resolves to its id
// (fleet.node's rule).
func (r *run) nodeIDs(name string, v starlark.Value) ([]string, error) {
	if v == nil || v == starlark.None {
		return nil, nil
	}
	names, err := r.nodeNames(name, v)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(names))
	for i, s := range names {
		n, err := r.lookupNode("fleet.place: "+name, s)
		if err != nil {
			return nil, err
		}
		out[i] = n.f.ID
	}
	return out, nil
}

func sortedKeys(m map[string]bool) []string {
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
