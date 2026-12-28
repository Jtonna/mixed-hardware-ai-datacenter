package script

import (
	"fmt"
	"sort"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// fleet.place: the scheduler's own placer, asked from a script.
//
// The script says what it needs (a total in MiB, measured or estimated)
// and how it may be placed (forced nodes, a node count, tiers, eviction);
// the scheduler answers with the nodes, in device order, each with its
// budget and the steady split the placer keeps. Which nodes are free, what
// may be evicted, each node's budget and the cluster's placement settings
// are the scheduler's: the script never passes them. The answer comes from
// a copy of those facts taken at the same moment as the node facts, so the
// same run always gets the same answer.

// PlaceRequest is one fleet.place call as the host sees it.
type PlaceRequest struct {
	// NeedMiB is the total the placement must hold. With EstimatePermille
	// nil it is a measured need (the budgets' sum must reach it); else an
	// estimate, raised by that margin, with DeviceMiB taken off every
	// node's budget first.
	NeedMiB          int64
	EstimatePermille *int64
	DeviceMiB        int64
	// FillReserveMiB is kept free on every node of the placement besides
	// its share.
	FillReserveMiB int64
	// Nodes forces the placement: exactly these nodes (names or ids, as
	// written), in this order, with no fit check. Split is copied into a
	// forced placement.
	Nodes []string
	Split []int64
	// MinNodes and MaxNodes bound an automatic placement's size (0: no
	// bound of the script's own; the setting max_pool always holds).
	MinNodes, MaxNodes int
	// Tiers, when set, are the only tiers (NodeFacts.Tier) a node may be in.
	Tiers []string
	// Exclude lists node ids the placement must leave out.
	Exclude []string
	// Evict: also place on nodes that one of Potluck's instances holds and
	// that may be evicted for this load; their instances are the victims.
	Evict bool
	// WarmFile is a catalog file: a node whose last ready load used it
	// goes first among equal nodes. Measured lists node ids that go first
	// after the warm ones (stored figures of this shape exist there).
	WarmFile string
	Measured []string
}

// PlacedNode is one node of a placement.
type PlacedNode struct {
	ID        string `json:"id"`
	BudgetMiB int64  `json:"budget_mib"`
	// SplitMiB is the node's weight in the steady split, 0 when the
	// placement keeps no steady split (the split is then by budget).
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
	TensorSplit []int64      `json:"tensor_split"`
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
type Placer interface {
	Place(req PlaceRequest) (PlaceResult, error)
}

func (r *run) fleetPlace(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	pl, ok := r.host.(Placer)
	if !ok {
		return nil, invalidf("fleet.place is not available here (this host has no placer)")
	}
	var need starlark.Int
	var est, dev, fill, nodesV, splitV, countV, minV, maxV, tiersV, exclV, warmV, measV starlark.Value
	evict := true
	if err := starlark.UnpackArgs(b.Name(), args, kwargs,
		"need_mib", &need, "estimate_permille?", &est, "device_mib?", &dev, "fill_reserve_mib?", &fill,
		"nodes?", &nodesV, "split?", &splitV, "count?", &countV, "min_nodes?", &minV, "max_nodes?", &maxV,
		"tiers?", &tiersV, "exclude?", &exclV, "evict?", &evict, "warm_file?", &warmV, "measured?", &measV); err != nil {
		return nil, invalidf("%v", err)
	}
	req := PlaceRequest{Evict: evict}
	var err error
	if req.NeedMiB, err = nonNeg("need_mib", need); err != nil {
		return nil, err
	}
	if est != nil && est != starlark.None {
		v, err := nonNeg("estimate_permille", est)
		if err != nil {
			return nil, err
		}
		req.EstimatePermille = &v
	}
	if req.DeviceMiB, err = optNonNeg("device_mib", dev); err != nil {
		return nil, err
	}
	if req.FillReserveMiB, err = optNonNeg("fill_reserve_mib", fill); err != nil {
		return nil, err
	}
	if req.Nodes, err = r.nodeNames("nodes", nodesV); err != nil {
		return nil, err
	}
	if req.Split, err = intList("split", splitV); err != nil {
		return nil, err
	}
	if len(req.Split) > 0 && len(req.Split) != len(req.Nodes) {
		return nil, invalidf("fleet.place: split has %d weights for %d forced nodes; split goes with nodes=, one weight per node", len(req.Split), len(req.Nodes))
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
	if warmV != nil && warmV != starlark.None {
		switch w := warmV.(type) {
		case *fileValue:
			req.WarmFile = w.rel
		case starlark.String:
			req.WarmFile = string(w)
		default:
			return nil, invalidf("fleet.place: warm_file must be a file (files.path) or a string, got %s", warmV.Type())
		}
	}
	if req.Measured, err = r.nodeIDs("measured", measV); err != nil {
		return nil, err
	}
	res, err := pl.Place(req)
	if err != nil {
		return nil, invalidf("fleet.place: %v", err)
	}
	return r.placementValue(res), nil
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
	split := make([]starlark.Value, len(res.TensorSplit))
	for i, w := range res.TensorSplit {
		split[i] = starlark.MakeInt64(w)
	}
	v := starlarkstruct.FromStringDict(starlark.String("placement"), starlark.StringDict{
		"ok":           starlark.Bool(res.OK),
		"nodes":        starlark.NewList(nodes),
		"victims":      strList(res.Victims),
		"tensor_split": starlark.NewList(split),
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

// intList unpacks None or a list of non-negative ints.
func intList(name string, v starlark.Value) ([]int64, error) {
	if v == nil || v == starlark.None {
		return nil, nil
	}
	it, ok := v.(starlark.Iterable)
	if !ok || v.Type() == "string" || v.Type() == "dict" {
		return nil, invalidf("fleet.place: %s must be a list of ints, got %s", name, v.Type())
	}
	var out []int64
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for i := 0; iter.Next(&x); i++ {
		n, err := nonNeg(fmt.Sprintf("%s[%d]", name, i), x)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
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
