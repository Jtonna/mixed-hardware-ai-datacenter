package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// fleet.place (internal/script place.go) over the placer and the stable
// order: the same candidates, budgets, evictables and settings a profile
// placed by Go gets, so a script that asks for the same need gets the same
// nodes. Nothing here knows an engine: the need is the script's.
//
// The facts are copied on the loop at the same moment as the script's node
// facts (scriptNodes), into a placeInput; the script runs off the loop and
// fleet.place works on that copy only, so one run always gets one answer.
// Only the nodes the script itself sees (scriptNodes of the same moment)
// are candidates, free or evictable, so fleet.place never answers a node
// the script cannot name in a role; a forced name outside them is missing.
// The scheduler's machine is never one of them.

// placeCand is a free node with the flags the request filters on.
type placeCand struct {
	cd     placer.Candidate
	noAuto bool // in no_auto_nodes: only a forced placement may use it
}

// placeEvict is an evictable instance with the flag the request filters on.
type placeEvict struct {
	ev     placer.Evictable
	noAuto bool // runs on a no_auto node: an automatic placement never evicts it
}

// placeInput is what fleet.place decides on.
type placeInput struct {
	free     []placeCand
	evict    []placeEvict
	capacity []placeCand // every reachable node at its plan budget
	// fresh: the view is fresh (the capacity check is skipped otherwise).
	fresh bool
	// ids and names resolve force_nodes as the view does: a node id, else a
	// host name (in lower case) to its id ("" for an ambiguous name).
	ids, names map[string]core.NodeID
	lastFile   map[core.NodeID]string
	// The fleet's own rules, which every engine gets the same:
	// placement_tolerance_mib (free figures this close are equal), the
	// shared-memory node margins and whether they count (tight.go).
	equalMiB                                           int
	marginMeasured, marginEstPermille, marginEstMinMiB int
	marginCounts                                       bool
	// placed are the run's automatic placements, in call order: written by
	// the run (off the loop), read on the loop only after its result came
	// (scriptRefit).
	placed []placedCall
	calls  int // fleet.place calls so far (MaxPlaceCalls)
}

// placedCall is one fleet.place call that placed automatically: the
// request as the placer took it and the nodes it gave.
type placedCall struct {
	req placer.Request
	ids []core.NodeID
}

// scriptPlaceInput copies the placement facts for a run of p's script whose
// entry has waited clock (0 for a plan check); visible are the run's node
// facts (scriptNodes).
func (c *schedCore) scriptPlaceInput(p *core.Profile, clock time.Duration, visible []script.NodeFacts) *placeInput {
	seen := map[core.NodeID]bool{}
	for _, f := range visible {
		seen[core.NodeID(f.ID)] = true
	}
	ev, _ := c.view.(EngineFactsView)
	hasAgent := func(id core.NodeID) bool {
		if ev == nil {
			return false
		}
		_, ok := ev.EngineFacts(id)
		return ok
	}
	d := c.cfg.Defaults
	in := &placeInput{fresh: c.fresh, ids: map[string]core.NodeID{}, names: map[string]core.NodeID{}, lastFile: map[core.NodeID]string{},
		equalMiB:       d.PlacementToleranceMiB,
		marginMeasured: d.MarginMeasuredMiB, marginEstPermille: d.MarginEstimatedPercent * 10, marginEstMinMiB: d.MarginEstimatedMinMiB,
		marginCounts: c.marginCounts()}
	// An automatic and a forced copy of p: they differ only in what
	// no_auto_nodes allows (autoOff, onNoAuto).
	auto := &core.Profile{Name: p.Name, Kind: p.Kind, Model: p.Model}
	forced := &core.Profile{Name: p.Name, Kind: p.Kind, Model: p.Model, ForceNodes: []string{"(fleet.place)"}}
	autoFree := map[core.NodeID]bool{}
	for _, cd := range c.freeCandidates(auto) {
		autoFree[cd.ID] = true
	}
	for _, cd := range c.freeCandidates(forced) {
		if cd.Local || !seen[cd.ID] {
			continue
		}
		cd.Warm, cd.Measured, cd.HostReading = false, false, false // the request's (see place)
		in.free = append(in.free, placeCand{cd: cd, noAuto: !autoFree[cd.ID]})
	}
	autoEv := map[string]bool{}
	for _, ev := range c.evictables(auto, clock) {
		autoEv[ev.Instance] = true
	}
	for _, ev := range c.evictables(forced, clock) {
		var nodes []placer.Candidate
		for _, cd := range ev.Nodes {
			if !cd.Local && seen[cd.ID] {
				cd.Warm, cd.Measured, cd.HostReading = false, false, false
				nodes = append(nodes, cd)
			}
		}
		if len(nodes) > 0 {
			ev.Nodes = nodes
			in.evict = append(in.evict, placeEvict{ev: ev, noAuto: !autoEv[ev.Instance]})
		}
	}
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok {
			continue
		}
		// a forced name resolves only among the nodes the script sees: any
		// other (the scheduler's machine, an excluded node) is answered as
		// a name no node has, so no answer tells a script an id it cannot
		// name; by hostname without the view (its Resolve logs an ambiguous
		// name), one two seen nodes share naming none
		if seen[id] {
			in.ids[string(id)] = id
			if h := strings.ToLower(n.Hostname); h != "" {
				if prev, dup := in.names[h]; dup && prev != id {
					in.names[h] = ""
				} else {
					in.names[h] = id
				}
			}
		}
		if f := c.lastFileOn(id); f != "" {
			in.lastFile[id] = f
		}
		// capacity: every reachable agent node, also one that takes no new
		// load now (paused, held by its agent), as the Go path counts it
		if n.Local || !c.reachable(n) || !hasAgent(id) {
			continue
		}
		in.capacity = append(in.capacity, placeCand{cd: placer.FromNode(n, c.planBudget(id, n)), noAuto: c.noAuto(n)})
	}
	return in
}

// Place answers one fleet.place call of a run (script.Placer).
func (h runHost) Place(ctx context.Context, req script.PlaceRequest) (script.PlaceResult, error) {
	if h.place == nil {
		return script.PlaceResult{}, errors.New("no placement facts in this run")
	}
	return h.place.placeContext(ctx, req)
}

// request is the placer request of req: the script's figures, and the
// fleet's rules applied as the Go path applies them (state.go request,
// reserve.go applyReserve and countReserve without a stored peak: a peak
// is the script's to add). The placer's own pool limit is set above any
// placement is at most script.MaxPlacePool nodes: the script's max_nodes
// when it passes one, else that bound.
func (in *placeInput) request(req script.PlaceRequest) (placer.Request, error) {
	if err := req.Check(); err != nil { // bounded figures: no sum or product below can wrap
		return placer.Request{}, err
	}
	r := placer.Request{MaxPool: script.MaxPlacePool, MinShareMiB: int(req.MinShareMiB), EqualMiB: in.equalMiB,
		DeviceOverheadMiB: int(req.PerNodeMiB), PerNodeReserveMiB: int(req.ReserveMiB),
		MinNodes: req.MinNodes, MaxNodes: req.MaxNodes}
	needOf := func(mib int64) placer.Need {
		if req.MarginPermille == nil {
			return placer.Measured(int(mib))
		}
		return placer.EstimatedMargin(int(mib), int(*req.MarginPermille))
	}
	r.Need = needOf(req.NeedMiB)
	switch {
	case !in.marginCounts:
	case r.Need.Measured && in.marginMeasured > 0:
		r.MarginMiB = in.marginMeasured
	case !r.Need.Measured && in.marginEstPermille > 0:
		r.MarginPermille, r.MarginMinMiB = in.marginEstPermille, in.marginEstMinMiB
	}
	if len(req.ByCount) > 0 {
		r.ByCount = make([]placer.CountNeed, len(req.ByCount))
		for k := 1; k < len(req.ByCount); k++ {
			r.ByCount[k] = placer.CountNeed{Need: needOf(req.ByCount[k]), MarginMiB: r.MarginMiB, MarginPermille: r.MarginPermille, MarginMinMiB: r.MarginMinMiB}
		}
	}
	for _, t := range req.Tiers {
		v, err := strconv.Atoi(t)
		if err != nil {
			return r, fmt.Errorf("tier %q is not a tier of this fleet (tiers are named by their priority, as node.tier says)", t)
		}
		r.AllowTiers = append(r.AllowTiers, v)
	}
	for _, name := range req.Nodes {
		id, ok := in.ids[name]
		if !ok {
			id = in.names[strings.ToLower(name)]
		}
		r.Force = append(r.Force, placer.ForcedNode{Name: name, ID: id})
	}
	return r, nil
}

// place is fleet.place on the copied facts, with no deadline (tests).
func (in *placeInput) place(req script.PlaceRequest) (script.PlaceResult, error) {
	return in.placeContext(context.Background(), req)
}

// placeContext is fleet.place on the copied facts; the search ends with an
// error when ctx (the script's deadline) does.
func (in *placeInput) placeContext(ctx context.Context, req script.PlaceRequest) (script.PlaceResult, error) {
	if in.calls++; in.calls > script.MaxPlaceCalls {
		return script.PlaceResult{}, fmt.Errorf("more than %d calls in one run", script.MaxPlaceCalls)
	}
	r, err := in.request(req)
	if err != nil {
		return script.PlaceResult{}, err
	}
	forced := len(r.Force) > 0
	excl := map[core.NodeID]bool{}
	for _, id := range req.Exclude {
		excl[core.NodeID(id)] = true
	}
	prefer := map[core.NodeID]bool{}
	for _, id := range req.Prefer {
		prefer[core.NodeID(id)] = true
	}
	// the stable order's tie-breaks: Warm, then Measured (the placer's
	// names for "last loaded this file" and "preferred")
	mark := func(cd placer.Candidate) placer.Candidate {
		cd.Warm = req.PreferLastLoaded != "" && in.lastFile[cd.ID] == req.PreferLastLoaded
		cd.Measured = prefer[cd.ID]
		return cd
	}
	if !forced && in.fresh {
		var cands []placer.Candidate
		for _, pc := range in.capacity {
			if !pc.noAuto {
				cands = append(cands, pc.cd)
			}
		}
		if err := placer.CheckCapacity(r, cands); err != nil {
			res := in.refusal(err)
			var np *placer.NoPlacement
			if errors.As(err, &np) && np.Reason == placer.ExceedsCapacity && !in.marginCounts && np.RequiredMiB > np.CapacityMiB {
				// as capacity() says it with the margin not counted (tight.go)
				res.Message += fmt.Sprintf("; short by %d MiB even without the margin", np.RequiredMiB-np.CapacityMiB)
			}
			return res, nil
		}
	}
	var free []placer.Candidate
	for _, pc := range in.free {
		if (pc.noAuto && !forced) || excl[pc.cd.ID] {
			continue
		}
		free = append(free, mark(pc.cd))
	}
	var pl core.Placement
	var victims []string
	// As a profile's own plan (gatedPlace, then evictPlan): a placement on
	// free nodes is taken when there is one; only without one does the
	// placer weigh evictions, whose order would otherwise trade a victim
	// for a better tier.
	freePl, freeErr := placer.PlaceContext(ctx, r, free)
	if ctx.Err() != nil {
		return script.PlaceResult{}, freeErr
	}
	if freeErr == nil {
		pl = freePl
	} else if req.Evict {
		var ev []placer.Evictable
		for _, pe := range in.evict {
			if pe.noAuto && !forced {
				continue
			}
			e := pe.ev
			e.Nodes = nil
			for _, cd := range pe.ev.Nodes {
				if !excl[cd.ID] {
					e.Nodes = append(e.Nodes, mark(cd))
				}
			}
			if len(e.Nodes) > 0 {
				ev = append(ev, e)
			}
		}
		res, err := placer.PlanContext(ctx, r, free, ev)
		if ctx.Err() != nil {
			return script.PlaceResult{}, err
		}
		if err != nil {
			return in.refusal(err), nil
		}
		pl, victims = res.Placement, res.Victims
	} else {
		return in.refusal(freeErr), nil
	}
	if !forced {
		ids := make([]core.NodeID, len(pl.Nodes))
		for i, pn := range pl.Nodes {
			ids[i] = pn.ID
		}
		in.placed = append(in.placed, placedCall{req: r, ids: ids})
	}
	out := script.PlaceResult{OK: true, Victims: append([]string{}, victims...),
		NeedMiB: int64(r.Need.MiB), RequiredMiB: int64(r.Need.WithMargin()), MaxNodes: r.MaxNodes, Missing: []string{}}
	for _, pn := range pl.Nodes {
		out.Nodes = append(out.Nodes, script.PlacedNode{ID: string(pn.ID), BudgetMiB: int64(pn.BudgetMiB), SplitMiB: int64(pn.SplitMiB)})
	}
	return out, nil
}

// refusal is a placer error as fleet.place reports it.
func (in *placeInput) refusal(err error) script.PlaceResult {
	out := script.PlaceResult{Reason: script.PlaceInvalid, Message: err.Error(), Victims: []string{}, Missing: []string{}}
	var np *placer.NoPlacement
	if !errors.As(err, &np) {
		return out
	}
	switch np.Reason {
	case placer.NoFit:
		out.Reason = script.PlaceNoFit
	case placer.ExceedsCapacity:
		out.Reason = script.PlaceExceedsCapacity
	case placer.ForcedUnavailable:
		out.Reason = script.PlaceForcedUnavailable
	}
	out.NeedMiB, out.RequiredMiB, out.CapacityMiB, out.MaxNodes = int64(np.NeedMiB), int64(np.RequiredMiB), int64(np.CapacityMiB), np.MaxNodes
	out.Missing = append(out.Missing, slices.Clone(np.Missing)...)
	return out
}

// scriptRefit is the Go path's start re-fit (lifecycle.go: placer.FitsNodes
// on the exact figures) for a script plan: every automatic placement the run
// asked for whose nodes the plan uses is held again to its request on the
// nodes' live budgets now, with the fleet's margins and reserve as the
// request carried them. The plan was made on a copy of the facts, up to a
// script timeout plus scriptReplan earlier (review M3). "" when it holds;
// else why, and the plan is run again: it never launches on the old
// figures. A forced placement has no fit check (as in Go); a placement the
// plan does not use whole is not the plan's and is not checked.
func (c *schedCore) scriptRefit(r *scriptRun, chk scriptCheck) string {
	if r == nil || r.place == nil {
		return ""
	}
	inPlan := map[core.NodeID]bool{}
	for _, rc := range chk.roles {
		inPlan[rc.id] = true
	}
	for _, call := range r.place.placed {
		used := len(call.ids) > 0
		for _, id := range call.ids {
			used = used && inPlan[id]
		}
		if !used {
			continue
		}
		cands := make([]placer.Candidate, len(call.ids))
		budgets := make([]int, len(call.ids))
		for i, id := range call.ids {
			n, _ := c.node(id)
			budgets[i] = c.liveBudget(id, n)
			cands[i] = placer.FromNode(n, budgets[i])
		}
		if !placer.FitsNodes(call.req, cands) {
			r.at = time.Time{} // run the script again on the facts of now (scriptPlan)
			return fmt.Sprintf("the placement fleet.place gave (%v) no longer holds its need on the live budgets %v; the script runs again", call.ids, budgets)
		}
	}
	return ""
}
