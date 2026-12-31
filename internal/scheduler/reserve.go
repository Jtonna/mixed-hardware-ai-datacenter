package scheduler

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// The memory reservation rule. The check before a launch is the only real
// protection of a shared-memory node, so a placement is held to what is
// reserved on its node: the load's need, plus a margin (margin_measured_mib)
// on shared memory. With placement_uses_reserved a node's free memory counts
// at the lower of its latest and its average figure, less what is reserved
// there and not measured as used yet.

// BasisMeasured is the basis of a reserved figure (the plan's memory section,
// the node view): a stated need.
const BasisMeasured = "measured"

// avgStale: what is placed on node id changed less than a window ago, so its
// average free figure still holds samples from before (an unloaded or
// evicted model's): it is not used then (review S5). With a window of 0 the
// average is the latest sample and never stale.
func (c *schedCore) avgStale(id core.NodeID) bool {
	if c.avgAlways {
		return false
	}
	w := c.cfg.Defaults.FreeAverageWindow
	ns := c.nodes[id]
	return w > 0 && ns != nil && !ns.heldChanged.IsZero() && c.now.Before(ns.heldChanged.Add(w))
}

// reservedShare is what the node of a one-node placement is expected to take
// for a profile, and the margin it is held to.
type reservedShare struct {
	ID         core.NodeID
	Total      int
	Basis      string
	Margin     int
	MarginRule string
}

// reservedShares is the reserved figure of p on the node of pl: the need of a
// command profile, or of a script instance on one node. Nil when the need is
// not known, or pl has more nodes (a script's roles state their own needs,
// which scriptFits checks per node).
func (c *schedCore) reservedShares(p *core.Profile, pl core.Placement) []reservedShare {
	info := c.need(p)
	if info.MiB <= 0 || len(pl.Nodes) != 1 {
		return nil
	}
	r := reservedShare{ID: pl.Nodes[0].ID, Basis: BasisMeasured, Total: info.MiB, MarginRule: "dedicated memory: no per-node margin"}
	if n, ok := c.node(r.ID); ok && n.SharedMemory && c.cfg.Defaults.MarginMeasuredMiB > 0 {
		r.Margin, r.MarginRule = c.cfg.Defaults.MarginMeasuredMiB, "margin_measured_mib"
	}
	return []reservedShare{r}
}

// ---- peaks ----

// recordBaseFree remembers, when an instance is created, each node's free
// figure as the view reported it: what the node gives up for the instance
// is measured against it (measured use, peaks).
func (c *schedCore) recordBaseFree(in *inst) {
	in.baseFree = map[core.NodeID]int{}
	in.baseUnsettled = map[core.NodeID]bool{}
	for _, pn := range in.placement.Nodes {
		if c.unsettledBase(pn.ID) {
			in.baseUnsettled[pn.ID] = true
		}
		if n, ok := c.raw[pn.ID]; ok && !n.FreeUnknown {
			in.baseFree[pn.ID] = n.FreeMiB
		}
	}
	in.planned = c.reservedShares(in.prof, in.placement) // peakcycle.go: reported only
}

// unsettledBase: an instance that ran left node id less than one
// free_average_window ago (at least releaseGrace): the memory it held may
// still be on its way back, so a free figure taken now is not a base an
// overhead reading can trust.
func (c *schedCore) unsettledBase(id core.NodeID) bool {
	ns := c.nodes[id]
	if ns == nil || ns.releasedAt.IsZero() {
		return false
	}
	if c.passReleased(id) && !c.passSettling(id) {
		// helperpass.go: the last release was a helper job's (no model
		// ran there), and its launch is seen ended with two readings since
		// (or nothing ran on the node): the figure is a trusted base.
		return false
	}
	w := c.cfg.Defaults.FreeAverageWindow
	if w <= 0 {
		w = releaseGrace
	}
	return c.now.Before(ns.releasedAt.Add(w))
}

// measuredUse is what node id gives up for instance in now: its free figure
// when the instance was created less its free figure now. ok is false when
// either is unknown.
func (c *schedCore) measuredUse(in *inst, id core.NodeID) (int, bool) {
	base, ok := in.baseFree[id]
	if !ok {
		return 0, false
	}
	n, ok := c.raw[id]
	if !ok || n.FreeUnknown {
		return 0, false
	}
	return max(base-n.FreeMiB, 0), true
}

// trackPeaks records, for every loaded instance, the most each node gave up
// for it in this load-to-unload cycle (in.cyclePeak), for a script's
// measurements (endScriptCycle) and the instanceUnloaded event
// (peakcycle.go).
func (c *schedCore) trackPeaks() {
	for _, in := range c.insts {
		if in.state != stReady && in.state != stDraining {
			continue
		}
		for _, pn := range in.placement.Nodes {
			if used, ok := c.measuredUse(in, pn.ID); ok {
				if in.cyclePeak == nil {
					in.cyclePeak = map[core.NodeID]int{}
				}
				in.cyclePeak[pn.ID] = max(in.cyclePeak[pn.ID], used)
			}
		}
		c.noteSettleUse(in) // peakcycle.go
	}
}

// normalStop: the instance was stopped by the scheduler or an operator, not
// by a failure.
func normalStop(in *inst) bool {
	r := in.stopReason
	if r == "" && in.victimOf != "" {
		return true
	}
	return r == "admin" || r == "ttl" || r == "shutdown" || strings.HasPrefix(r, "evicted for ")
}

// ---- the node side ----

// reservedOn is what is reserved on node id: the instance holding it (placed,
// loading, loaded or stopping), with its reserved share there. ok is false
// when nothing holds the node or the share cannot be told.
func (c *schedCore) reservedOn(id core.NodeID) (in *inst, r reservedShare, ok bool) {
	ns := c.nodes[id]
	if ns == nil || ns.holder == "" {
		return nil, r, false
	}
	in = c.insts[ns.holder]
	if in == nil {
		return nil, r, false
	}
	shares := c.reservedShares(in.prof, in.placement)
	for i, pn := range in.placement.Nodes {
		if pn.ID == id && i < len(shares) {
			return in, shares[i], true
		}
	}
	return in, r, false
}

// unmeasuredReserve is the part of what is reserved on node id that its free
// figure does not show yet: reserved - measured use, at least 0. A node
// whose use cannot be measured counts its whole reservation.
func (c *schedCore) unmeasuredReserve(id core.NodeID) int {
	in, r, ok := c.reservedOn(id)
	if !ok || in == c.fitting {
		return 0
	}
	used, known := c.measuredUse(in, id)
	if !known {
		return r.Total
	}
	return max(r.Total-used, 0)
}

// ---- views ----

// nodeReservation fills the reservation part of a node's status.
func (c *schedCore) nodeReservation(id core.NodeID, n core.Node, s *NodeStatus) {
	s.FreeForNewLoadMiB = c.liveBudget(id, n)
	if n.FreeAvgKnown {
		v := n.FreeAvgMiB
		s.FreeAvgMiB = &v
	}
	s.Reserved = []NodeReservation{}
	in, r, ok := c.reservedOn(id)
	if !ok {
		return
	}
	s.Reserved = append(s.Reserved, NodeReservation{Profile: in.prof.Name, State: in.state.String(), Basis: r.Basis, ContextMiB: r.Total, TotalMiB: r.Total})
	s.ReservedMiB = r.Total
	if used, known := c.measuredUse(in, id); known {
		drift := used - r.Total
		s.MeasuredUsedMiB, s.DriftMiB = &used, &drift
		if warn := c.cfg.Defaults.ReservedDriftWarnMiB; drift > warn {
			s.DriftWarning = fmt.Sprintf("the node gave up %d MiB since %s was placed, %d MiB more than is reserved for it (warn above %d MiB): something else uses memory there, or the need is too low",
				used, in.prof.Name, drift, warn)
		}
	}
}

// memoryRows is, for each node of placement pl, what p will take there, what
// the node has and what remains. The nodes held by a profile in freed (p
// itself, the victims of an eviction) count at their figure with nothing of
// ours loaded; one held by a victim is held to what the node is known to give
// back (evictedFree) and its row is marked (victimFreed). ok is false when the
// need is unknown. The plan's memory section and the reservation gate both
// use it, so the plan's fits is the decision.
func (c *schedCore) memoryRows(p *core.Profile, pl core.Placement, freed map[string]bool) (rows []PlanMemoryNode, ok bool) {
	shares := c.reservedShares(p, pl)
	if shares == nil {
		return nil, false
	}
	for i, pn := range pl.Nodes {
		n, _ := c.node(pn.ID)
		r := shares[i]
		e := PlanMemoryNode{ID: pn.ID, Node: nodeLabel(pn.ID, n), Shared: n.SharedMemory, TotalMiB: n.TotalMiB,
			ContextMiB: r.Total, WillTakeMiB: r.Total, Basis: r.Basis, FreeNowMiB: n.FreeMiB, HeadroomMiB: n.HeadroomMiB, MarginMiB: r.Margin, MarginRule: r.MarginRule,
			ReservedBy: []PlanReservedBy{}, AvailableMiB: c.liveBudget(pn.ID, n)}
		e.FreeAvgMiB, e.FreeAvgKnown = e.FreeNowMiB, n.FreeAvgKnown
		if n.FreeAvgKnown {
			e.FreeAvgMiB = n.FreeAvgMiB
		}
		if in, held, ok := c.reservedOn(pn.ID); ok {
			e.ReservedBy = append(e.ReservedBy, PlanReservedBy{Profile: in.prof.Name, MiB: held.Total, State: in.state.String()})
			if freed[in.prof.Name] {
				free := c.emptyFree(in, pn.ID, n, held.Total)
				if in.prof.Name != p.Name {
					free, e.victimFreed = c.evictedFree(in, pn.ID, free), true
				}
				e.AvailableMiB = free - n.HeadroomMiB
			}
		}
		e.SpareMiB = e.AvailableMiB - e.WillTakeMiB
		e.RemainsMiB = e.SpareMiB - e.MarginMiB
		c.planFigures(&e, pn.ID, n, freedHere(c, pn.ID, freed)) // planfigures.go
		rows = append(rows, e)
	}
	return rows, true
}

// reportedUse is the device memory in's own log names (MiB): only a command
// profile's log is read, and buffers it put on other machines (named by their
// address, "RPC0[...]") do not count. ok is false when it names none. It is
// for emptyFree only: no answer, event or log line shows it.
func (c *schedCore) reportedUse(in *inst) (mib float64, ok bool) {
	if in.prof.Kind != core.KindCommand || in.child == nil {
		return 0, false
	}
	for _, d := range instance.ReportedMem(in.child) {
		if !d.Host && !strings.Contains(d.Name, "[") {
			mib, ok = mib+d.TotalMiB(), true
		}
	}
	return mib, ok
}

// emptyFree is node id's free figure plus what in, the instance holding it
// with held MiB reserved, uses there: what its own log names, which other
// programs cannot raise, else what the node gave up since it was created. It
// is the free figure the node would have with nothing of ours loaded. An
// estimate; the checks made when an instance is placed after the eviction
// stay.
func (c *schedCore) emptyFree(in *inst, id core.NodeID, n core.Node, held int) int {
	if rep, known := c.reportedUse(in); known {
		held = min(int(math.Ceil(rep-1e-6)), held)
	} else if used, known := c.measuredUse(in, id); known {
		held = min(used, held)
	}
	return min(n.FreeMiB+held, n.TotalMiB) // what is freed cannot exceed what is there
}

// reserveGate is the reservation rule's check of a placement the placer
// found for p (victims are the profiles an eviction would stop): every node
// must keep remains_mib >= 0 in memoryRows. It returns why not, or "" when
// it fits or the need is unknown.
func (c *schedCore) reserveGate(p *core.Profile, pl core.Placement, victims []string) (why string) {
	c.gated = gateMark{profile: p.Name, nodes: placementIDs(pl), step: c.steps}
	defer func() { c.gated.passed = why == "" }()
	freed := map[string]bool{p.Name: true}
	for _, v := range victims {
		freed[v] = true
	}
	rows, ok := c.memoryRows(p, pl, freed)
	if !ok {
		return ""
	}
	if node, by := c.rowsShort(rows); by > 0 {
		if !c.marginCounts() {
			return fmt.Sprintf("memory reservation: short by %d MiB on %s even without the margin (need above what it has, the headroom kept)", by, node)
		}
		return fmt.Sprintf("memory reservation: node %s would be short by %d MiB (need + margin above what it has)", node, by)
	}
	return evictMarginShort(rows, victims)
}

// evictMarginShort: an eviction is not started for a tight fit on a node
// whose figure counts a victim's memory as freed. What a node gives back
// when a model is stopped is not measured until it is stopped (a real
// cluster gave back about 270 MiB less than was reported), so a
// load that fits there without its margin may be refused once the victim
// is gone: the margin must be met on such a node. "" when it is.
func evictMarginShort(rows []PlanMemoryNode, victims []string) string {
	for _, r := range rows {
		if r.victimFreed && r.RemainsMiB < 0 {
			return fmt.Sprintf("memory reservation: no eviction for a tight fit on a node a victim's memory is counted as freed on: node %s would keep %d MiB spare after stopping %s, below its margin %d MiB (what a node gives back is not known until the model is stopped)",
				r.Node, r.SpareMiB, strings.Join(victims, ", "), r.MarginMiB)
		}
	}
	return ""
}

// evictedFree is what node id would have once victim in is stopped
// (emptyFree's figure, free), never above the node's free figure when in
// was created, when that base was settled: a node is not expected to give
// back more than in took there.
func (c *schedCore) evictedFree(in *inst, id core.NodeID, free int) int {
	if base, ok := in.baseFree[id]; ok && !in.baseUnsettled[id] {
		return min(free, base)
	}
	return free
}

// planMemory is the memory section of a plan: on the placement made (or,
// with none, on the nodes the profile would be spread over), what each node
// will take, what it has, what is reserved
// there and what remains. The nodes of the profile's own instance and of the
// plan's victims count as freed (for a loaded profile: as if reloaded).
func (c *schedCore) planMemory(p *core.Profile, placed *core.Placement, victims []PlanVictim) *PlanMemory {
	m := &PlanMemory{PlacementUsesReserved: c.cfg.Defaults.PlacementUsesReserved, Decides: true, Nodes: []PlanMemoryNode{}}
	var pl core.Placement
	if placed != nil && len(placed.Nodes) > 0 {
		pl = *placed
		if c.insts[p.Name] != nil {
			m.Note = "the profile is loaded: fits says whether it would fit again if reloaded on its nodes"
		}
	} else {
		m.Hypothetical = true
		pl = c.hypotheticalPlacement(p)
		if len(pl.Nodes) == 0 {
			m.Note = "no node can take a share of this profile now"
			return m
		}
	}
	freed := map[string]bool{p.Name: true}
	for _, v := range victims {
		freed[v.Profile] = true
	}
	rows, ok := c.memoryRows(p, pl, freed)
	if !ok {
		return nil
	}
	m.Nodes = rows
	m.ShortNode, m.ShortfallMiB = c.rowsShort(rows)
	m.Fits = !m.Hypothetical && m.ShortfallMiB == 0
	m.TightFit = len(c.markTight(m.Nodes)) > 0 && m.Fits
	if m.Hypothetical && m.ShortfallMiB == 0 {
		m.Note = "no placement now although these nodes have the memory: they are held, claimed, settling or not allowed for the profile"
	}
	return m
}

// hypotheticalPlacement is where a command profile with no placement would
// go: the local node; none when it may not be used now.
func (c *schedCore) hypotheticalPlacement(p *core.Profile) core.Placement {
	for _, id := range c.sortedNodeIDs() {
		if n, ok := c.node(id); ok && c.eligible(id) && n.Local && localOnly(p) {
			return core.Placement{Nodes: []core.PlacedNode{{ID: id, Addr: n.Addr, Local: true, BudgetMiB: c.liveBudget(id, n)}}}
		}
	}
	return core.Placement{}
}

// gateMark is the latest gate call: the profile, the node set, the step it
// was made in, and whether it passed (checkGated).
type gateMark struct {
	profile string
	nodes   []string
	step    uint64
	passed  bool
}

// checkGateBeforeLaunch makes every launch check that the gate passed for
// this profile and node set in the same step (the tests turn it on): a
// launch path that skips the gate, or launches after a refusal, panics
// (review SB2, third review TN1).
var checkGateBeforeLaunch = false

// checkGated is called where an instance starts to take memory: the child
// launch in fleet membership and the worker launches with agents.
func (c *schedCore) checkGated(in *inst) {
	if !checkGateBeforeLaunch {
		return
	}
	g := c.gated
	if g.profile != in.prof.Name || g.step != c.steps || !slices.Equal(g.nodes, placementIDs(in.placement)) || !g.passed {
		panic(fmt.Sprintf("scheduler: %s launched on %v without a passed gate in this step (last gate: %s on %v, step %d of %d, passed %v)",
			in.prof.Name, placementIDs(in.placement), g.profile, g.nodes, g.step, c.steps, g.passed))
	}
}

// placementIDs is pl's node ids in device order.
func placementIDs(pl core.Placement) []string {
	out := make([]string, len(pl.Nodes))
	for i, n := range pl.Nodes {
		out[i] = string(n.ID)
	}
	return out
}
