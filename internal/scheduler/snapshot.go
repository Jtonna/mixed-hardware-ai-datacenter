package scheduler

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fleet"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

// Read-only views of the core. None of these changes scheduling state.

// cmdline is the command line shown for an instance: the child's argv once
// it runs. Before that a script's serving role is shown as planned; a kind:
// command line, whose port is not known yet, is not shown.
func (c *schedCore) cmdline(in *inst) string {
	if in.argv != nil {
		return instance.RenderCommand(in.argv)
	}
	if in.script != nil { // script.go: the serving role's program and arguments
		return instance.RenderCommand(append([]string{scriptProgram(in.script.role)}, in.script.role.Args...))
	}
	return ""
}

func (c *schedCore) runningList() []RunningInstance {
	var out []RunningInstance
	for _, in := range c.sortedInsts() {
		r := RunningInstance{Profile: in.prof.Name, State: in.state.running(), Cmd: c.cmdline(in), Script: c.instScriptView(in)}
		if in.state == stStarting {
			r.Load = c.loadReport(in)
		}
		if in.state == stReady || in.state == stDraining {
			r.ReadySince = in.readyAt
		}
		out = append(out, r)
	}
	return out
}

func (c *schedCore) profileStates() []ProfileState {
	names := make([]string, 0, len(c.cfg.Profiles))
	for n := range c.cfg.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]ProfileState, 0, len(names))
	for _, n := range names {
		ps := ProfileState{Name: n, State: RunningStopped}
		if in := c.insts[n]; in != nil {
			ps.State = in.state.running()
			if ps.State == RunningReady {
				ps.ReadySince = in.readyAt
			}
		}
		out = append(out, ps)
	}
	return out
}

// upstream is the address of a ready or draining instance (design 9,
// /upstream). It never waits and never starts anything.
func (c *schedCore) upstream(profile string) (string, bool) {
	in := c.insts[profile]
	if in == nil || (in.state != stReady && in.state != stDraining) || in.child == nil {
		return "", false
	}
	return instance.AddrOf(in.child), true
}

func (c *schedCore) instStatus(in *inst) InstanceStatus {
	s := InstanceStatus{
		Profile: in.prof.Name, State: in.state.String(), RunningState: in.state.running(),
		Cmd: c.cmdline(in), LogFile: in.logFile, Created: in.created, LastUsed: in.lastUsed, LoadDuration: in.loadDuration,
		InFlight: in.inFlight, Waiters: len(in.waiters), VictimOf: in.victimOf, Drain: in.drain,
		ModelFile: in.modelFile(), RequestsServed: in.served,
		StaleProfile: c.staleProfile(in), LoadMode: c.loadModeOf(in),
	}
	s.Script = c.instScriptView(in) // script.go
	if in.state == stStarting {
		s.Phase = in.phase.String()
		if in.phase == phLoading {
			s.LoadDeadline = in.loadDL
		}
	}
	if in.state == stReady || in.state == stDraining {
		s.ReadySince = in.readyAt
	}
	if (in.state == stReady || in.state == stDraining) && in.inFlight > 0 {
		s.RunsEtaS = c.drainETA(in)
	}
	if in.drain && in.state == stDraining {
		s.DrainEtaS = s.RunsEtaS
	}
	if in.state == stStarting {
		v := c.loadElapsed(in)
		s.LoadElapsedS = &v
		s.Load = c.loadReport(in)
	}
	if in.child != nil {
		s.Addr = instance.AddrOf(in.child)
	}
	s.Nodes = c.placedStatus(in.placement)
	c.reportedMemory(in, &s)
	c.memberRoles(in, &s) // zonefacts.go
	return s
}

// reportedMemory fills s with the buffers a command profile's own log names.
func (c *schedCore) reportedMemory(in *inst, s *InstanceStatus) {
	if in.prof.Kind != core.KindCommand || in.child == nil {
		return
	}
	for _, d := range instance.ReportedMem(in.child) {
		m := DeviceMemory{Name: d.Name, ModelMiB: d.ModelMiB, KVMiB: d.KVMiB, ComputeMiB: d.ComputeMiB, TotalMiB: d.TotalMiB()}
		switch {
		case d.Host:
			s.HostMemory = append(s.HostMemory, m)
			continue
		case strings.Contains(d.Name, "[") || len(s.Nodes) == 0:
			s.Unmatched = append(s.Unmatched, m)
		default: // a command profile has one node
			s.Nodes[0].Memory = append(s.Nodes[0].Memory, m)
		}
		s.DeviceTotalMiB += m.TotalMiB
	}
}

func (c *schedCore) statusDoc() Status {
	st := Status{Time: c.now, ShuttingDown: c.shutdown, RecentLoads: c.recentLoads(), ConfigRevision: c.cfg.Revision, Configured: c.cfg.Configured}
	for _, in := range c.sortedInsts() {
		st.Instances = append(st.Instances, c.instStatus(in))
	}
	starting := c.anyStarting()
	for _, e := range c.orderedEntries() {
		st.Queue = append(st.Queue, EntryStatus{
			Profile: e.prof.Name, Created: e.created, Age: c.now.Sub(e.created), Clock: e.clock,
			ClockRunning: !e.claimed() && !starting, Waiters: len(e.waiters), Claimed: e.claimed(),
			Claim: append([]core.NodeID(nil), e.claim...), Victims: append([]string(nil), e.victims...),
			VictimsStopped: e.stoppedAny,
		})
		if last := &st.Queue[len(st.Queue)-1]; !e.claimed() && c.insts[e.prof.Name] == nil {
			_, last.WaitReason = c.waitWhy(e.prof)
			if e.held.text != "" {
				last.WaitReason += "; " + e.held.text
			}
		}
	}
	for _, id := range c.sortedNodeIDs() {
		ns := c.nodes[id]
		if ns != nil && c.now.Before(ns.quarUntil) {
			st.Quarantines = append(st.Quarantines, c.quarantineStatus(id, ns)) // zonefacts.go
		}
	}
	names := make([]string, 0, len(c.backoffs))
	for n := range c.backoffs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if b, on := c.backoffActive(n); on {
			st.Backoffs = append(st.Backoffs, BackoffStatus{Profile: n, Until: b.until, Level: b.level})
		}
	}
	refused := make([]string, 0, len(c.lastRefusal))
	for n := range c.lastRefusal {
		refused = append(refused, n)
	}
	sort.Strings(refused)
	for _, n := range refused {
		st.LastRefusals = append(st.LastRefusals, c.lastRefusal[n])
	}
	st.View = ViewStatus{Age: c.age, Connected: c.view.Connected(), Stale: !c.fresh}
	if c.age == fleet.NeverReceived {
		st.View.Age = -1
	}
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok {
			// A node that left the fleet view altogether is still listed while
			// it is tracked as hung after node loss (design 8.4a).
			if h := c.health[id]; h != nil {
				st.View.Nodes = append(st.View.Nodes, NodeStatus{ID: id, Addr: h.addr, Health: c.healthStatus(h),
					Recovery: c.recoveryStatus(c.recov[id])})
			}
			continue
		}
		s := NodeStatus{ID: id, Hostname: n.Hostname, Local: n.Local, Online: n.Online, Addr: n.Addr, Priority: n.Priority, TierIndex: n.TierIndex,
			Eligible: c.eligible(id), Excluded: c.excluded(n), Auto: !c.noAuto(n), Unplaced: c.unplaced[id], UnplacedMessage: c.unplacedMsg[id], TotalMiB: n.TotalMiB, FreeMiB: n.FreeMiB, LiveBudgetMiB: c.liveBudget(id, n),
			EmptyMiB: c.emptyMiB(id, n), PlanBudgetMiB: c.planBudget(id, n)}
		s.ExcludedBy, _ = c.cfg.ExcludedBy(n.ID, n.Hostname)
		if ns := c.nodes[id]; ns != nil {
			s.Holder, s.ClaimedBy, s.Settling = ns.holder, ns.claim, ns.settle.String()
			if ns.settle != setNone {
				s.SettleUntil = ns.settleAt
			}
			if c.now.Before(ns.quarUntil) {
				s.Quarantined = ns.quarUntil
			}
			s.MissingSince = ns.missingSince
		}
		c.zoneNodeFacts(id, n, c.nodes[id], &s) // zonefacts.go
		if h := c.health[id]; h != nil {
			s.Health = c.healthStatus(h)
		}
		s.Recovery = c.recoveryStatus(c.recov[id])
		if n.RPCServerMemKnown {
			v := n.RPCServerMemMiB
			s.RPCServerMemMiB = &v
		}
		if n.RPCServerVersion != "" {
			v := n.RPCServerVersion
			s.RPCServerVersion = &v
		}
		c.nodeReservation(id, n, &s) // reserve.go
		st.View.Nodes = append(st.View.Nodes, s)
	}
	return st
}

func (c *schedCore) placedStatus(pl core.Placement) []PlacedNodeStatus {
	var out []PlacedNodeStatus
	for _, pn := range pl.Nodes {
		out = append(out, PlacedNodeStatus{ID: pn.ID, Addr: pn.Addr, Local: pn.Local, BudgetMiB: pn.BudgetMiB})
	}
	return out
}

// planNeed fills r's memory need from p's need as every fit decision sees
// it. A plan that rejects or backs off before placing carries it too.
func (c *schedCore) planNeed(r *PlanReport, p *core.Profile) {
	info := c.need(p)
	r.NeedMiB, r.FitNeedMiB, r.NeedBasis, r.Measured = info.MiB, info.MiB, string(info.Source), true
}

// dryPlan is POST /api/plan for a command profile (a script's is
// scriptDryPlan): what a request for profile would meet now. It changes
// nothing.
func (c *schedCore) dryPlan(profile string) (r PlanReport) {
	r = PlanReport{Profile: profile}
	p := c.cfg.Profiles[profile]
	if p == nil {
		r.Action, r.Reason = PlanReject, string(ReasonUnknownModel)
		return r
	}
	r.Host = core.HostServer // a command profile runs there only
	var placed *core.Placement
	defer func() {
		r.Memory = c.planMemory(p, placed, r.Victims) // reserve.go
		if r.Memory != nil && r.Memory.TightFit && (r.Action == PlanStart || r.Action == PlanEvict) {
			r.TightFit = true // tight.go
			if text := tightText(c.markTight(r.Memory.Nodes)); r.Reason == "" {
				r.Reason = text
			} else {
				r.Reason += "; " + text
			}
		}
	}()
	if c.shutdown {
		r.Action, r.Reason = PlanReject, string(ReasonShuttingDown)
		return r
	}
	c.planNeed(&r, p)
	in := c.insts[profile]
	if b, on := c.backoffActive(profile); on {
		r.Action, r.Reason = PlanBackoff, fmt.Sprintf("backed off until %s", b.until.Format("15:04:05"))
		return r
	}
	if in != nil {
		r.Instance = in.state.String()
		r.Placement, placed = c.placedStatus(in.placement), &in.placement
		switch in.state {
		case stReady:
			r.Action = PlanServe
		case stStarting:
			r.Action = PlanWait
		default:
			r.Action, r.Reason = PlanQueue, fmt.Sprintf("waits for the %s instance to go", in.state)
		}
		return r
	}
	if why, entry, bad := c.localExcluded(p); bad {
		r.Action, r.Reason, r.ExcludedBy = PlanReject, why, entry
		return r
	}
	if e := c.gateRefusal(p); e != nil { // loadgate.go; after the exclusion, as in the queue
		r.Action, r.Reason = PlanReject, e.Message
		return r
	}
	if err := c.capacity(p); err != nil {
		var np *placer.NoPlacement
		if errors.As(err, &np) {
			r.RequiredMiB, r.CapacityMiB = np.RequiredMiB, np.CapacityMiB
		}
		r.Action, r.Reason = PlanReject, err.Error()+c.excludedNote(p)
		return r
	}
	if e := c.entries[profile]; e != nil {
		r.Action = PlanQueue
		r.Reason = fmt.Sprintf("joins the queued entry (%d waiting, claimed %v)", len(e.waiters), e.claimed())
		return r
	}
	// As place, plan and gateNeverFits decide it.
	req := c.request(p)
	pl, perr := placer.Place(req, c.freeCandidates(p, false))
	gate := ""
	if perr == nil {
		if gate = c.reserveGate(p, pl, nil); gate == "" {
			r.Action, r.Placement, placed = PlanStart, c.placedStatus(pl), &pl
			return r
		}
	}
	if ev := c.evictables(p, 0, false); len(ev) > 0 {
		if res, err := placer.Plan(req, c.freeCandidates(p, false), ev); err == nil {
			g := c.reserveGate(p, res.Placement, res.Victims)
			switch {
			case g == "" && c.evictWaits(p, res.Placement, res.Victims, time.Time{}):
				r.Action, r.Reason = PlanQueue, "waits until the average free figure of its nodes counts again after a release: the eviction would pass only without it"
				return r
			case g == "":
				r.Action, r.Placement, placed = PlanEvict, c.placedStatus(res.Placement), &res.Placement
				for _, v := range res.Victims {
					r.Victims = append(r.Victims, PlanVictim{Profile: v, Busy: c.insts[v].inFlight > 0})
				}
				return r
			case gate == "":
				gate = g
			}
		}
	}
	if gate != "" && perr == nil {
		if ne := c.gateNeverFits(p, pl); ne != nil {
			r.Action, r.Reason, r.Placement = PlanReject, ne.Message, c.placedStatus(pl)
			r.RequiredMiB, r.CapacityMiB = ne.NeedMiB, ne.CapacityMiB
			return r
		}
	}
	r.Action = PlanQueue
	_, r.Reason = c.waitWhy(p)
	if gate != "" {
		r.Reason = gate
	}
	return r
}

// The load modes: how the nodes of a script instance get the weights.
const (
	LoadModeFileRead = "file_read" // the nodes may read the model file themselves (worker_model_dir)
	LoadModePushed   = "pushed"    // they may not: the serving role sends it
	LoadModeLocal    = "local"     // no other node takes part
)

func (c *schedCore) loadModeOf(in *inst) string {
	if in.script == nil {
		return ""
	}
	for _, pn := range in.placement.Nodes {
		if !pn.Local {
			if c.cfg.Defaults.WorkerModelDir {
				return LoadModeFileRead
			}
			return LoadModePushed
		}
	}
	return LoadModeLocal
}
