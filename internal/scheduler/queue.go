package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

var timeZero time.Time

// accumulate advances every unclaimed entry's queue_timeout clock by the
// time since the last step, unless an instance was starting during that
// time (design 8.3). State does not change between steps, so the state
// left by the previous step decides.
func (c *schedCore) accumulate() {
	if c.last.IsZero() {
		c.last = c.now
		return
	}
	d := c.now.Sub(c.last)
	if d <= 0 || c.anyStarting() {
		return
	}
	for _, e := range c.entries {
		if !e.claimed() {
			e.clock += d
		}
	}
}

// runPasses runs the queue pass of design 8.3 after every event.
//
// DESIGN: 8.3 says "one pass". A pass can unblock an entry it has already
// visited (entry B, younger than A, drops its claim in step 5 and its
// draining victim returns to ready and admits A's waiters, or frees what
// A needs); with exactly one pass that progress would wait for an
// unrelated event, possibly forever. The pass is repeated (at most
// maxPassesPerStep times) while it changes something; each repeat applies
// the same rules in the same order.
func (c *schedCore) runPasses() {
	for i := 0; i < maxPassesPerStep; i++ {
		c.changed = false
		for _, e := range c.orderedEntries() {
			if c.entries[e.prof.Name] == e {
				c.evalEntry(e)
			}
		}
		if !c.changed {
			return
		}
	}
}

func (c *schedCore) evalEntry(e *entry) {
	p := e.prof
	e.held = heldReason{}
	if c.shutdown {
		c.answerEntry(e, err503(ReasonShuttingDown, "the scheduler is shutting down", queueRetryAfter))
		return
	}
	if b, on := c.backoffActive(p.Name); on {
		c.answerEntry(e, err503(ReasonBackoff, fmt.Sprintf("profile %s is backed off after a failed load", p.Name), b.until.Sub(c.now)))
		return
	}
	if isScript(p) {
		c.evalScriptEntry(e) // script.go: its own placement from the script's plan
		return
	}
	if why, _, bad := c.localExcluded(p); bad && c.insts[p.Name] == nil {
		c.answerEntry(e, c.excludedErr(p, why))
		return
	}
	if c.insts[p.Name] == nil && !e.claimed() && len(e.waiters) > 0 {
		if err := c.gateRefusal(p); err != nil { // loadgate.go: no load can start before a restart
			c.log.Warn("load gate closed; request refused", "profile", p.Name, "instance_key", e.key, "waiters", len(e.waiters), "reason", err.Message)
			c.answerEntry(e, err)
			return
		}
	}
	if e.claimed() {
		switch {
		case c.claimBroken(e):
			// Step 5: a claimed node is no longer eligible.
			c.dropClaim(e)
			if len(e.waiters) == 0 {
				c.deleteEntry(e) // step 6, third case
				return
			}
		case len(e.waiters) == 0 && !e.stoppedAny:
			// Step 6, first case: nothing was unloaded for it yet.
			c.dropClaim(e)
			c.deleteEntry(e)
			return
		case c.claimSettled(e):
			// Step 4.
			if c.startOnClaim(e) {
				return
			}
			if len(e.waiters) == 0 {
				c.deleteEntry(e)
				return
			}
		default:
			return // waiting for victims and settling
		}
	}
	if len(e.waiters) == 0 {
		c.deleteEntry(e)
		return
	}
	if c.insts[p.Name] == nil {
		if c.place(e) {
			return
		}
		c.noteOccupied(e) // occupied.go: observation only
		if c.plan(e) {
			return
		}
	}
	c.checkTimeout(e)
}

// place is step 1: the placer over the free nodes at live budgets.
func (c *schedCore) place(e *entry) bool {
	pl, err := placer.Place(c.request(e.prof), c.freeCandidates(e.prof, false))
	if err != nil {
		return false
	}
	if c.reserveGate(e.prof, pl, nil) != "" {
		if ne := c.gateNeverFits(e.prof, pl); ne != nil {
			c.log.Warn("request cannot fit even with nothing of ours in the way; refused", "profile", e.prof.Name, "instance_key", e.key,
				"need_mib", ne.NeedMiB, "available_mib", ne.CapacityMiB, "nodes", placementIDs(pl), "reason", ne.Message)
			c.answerEntry(e, ne)
			return true
		}
		return false
	}
	c.deleteEntry(e)
	c.startInstance(e.prof, pl, e.waiters, e)
	return true
}

// plan is step 2: the placer over free nodes plus evictable instances.
func (c *schedCore) plan(e *entry) bool {
	ev := c.evictables(e.prof, e.clock, false)
	if len(ev) == 0 {
		text, names := c.noEvictableText(e.prof, e.clock)
		c.noteHeld(e, heldNoEvictable, names, text)
		return false
	}
	res, err := placer.Plan(c.request(e.prof), c.freeCandidates(e.prof, false), ev)
	if err != nil {
		var names []string
		for _, e2 := range ev {
			names = append(names, e2.Instance)
		}
		c.noteHeld(e, heldNoPlan, names, heldPrefix+"it does not fit even with every evictable model unloaded ("+strings.Join(names, ", ")+"): "+err.Error())
		return false
	}
	if gate := c.reserveGate(e.prof, res.Placement, res.Victims); gate != "" {
		rule, by := heldGate, "the reservation gate"
		if strings.Contains(gate, "no eviction for a tight fit") {
			rule, by = heldTightFit, "the tight-fit rule"
		}
		c.noteHeld(e, rule, res.Victims, heldPrefix+"evicting "+c.victimsWords(res.Victims)+" was refused by "+by+": "+gate)
		return false
	}
	if c.evictWaits(e.prof, res.Placement, res.Victims, e.evictHeld) {
		if e.evictHeld.IsZero() {
			e.evictHeld = c.now
		}
		c.noteHeld(e, heldAverageStale, res.Victims, heldPrefix+"evicting "+c.victimsWords(res.Victims)+" waits until the average free figure of its zones counts again after a release (at most free_average_window, "+c.cfg.Defaults.FreeAverageWindow.String()+")")
		return false
	}
	c.claimFor(e, res.Placement.Nodes, res.Victims, "")
	return true
}

// claimFor makes e's claim on nodes and evicts victims for it (step 2);
// why, when set, says what the room is for in the eviction record.
func (c *schedCore) claimFor(e *entry, nodes []core.PlacedNode, victims []string, why string) {
	e.claim = make([]core.NodeID, 0, len(nodes))
	for _, n := range nodes {
		e.claim = append(e.claim, n.ID)
		c.ns(n.ID).claim = e.prof.Name
	}
	e.victims = nil
	e.stoppedAny = false
	c.changed = true
	c.log.Info("claim made", "profile", e.prof.Name, "instance_key", e.key, "nodes", nodeIDStrings(e.claim), "victims", slices.Clone(victims),
		"waiters", len(e.waiters))
	c.addVictims(e, victims, why)
}

// addVictims evicts victims for e's claim: an idle one stops, a busy one
// drains first.
func (c *schedCore) addVictims(e *entry, victims []string, why string) {
	e.victims = append(e.victims, victims...)
	c.occEvicted(e, victims) // occupied.go
	c.changed = true
	room := ""
	if why != "" {
		room = " (" + why + ")"
	}
	for _, v := range victims {
		in := c.insts[v]
		c.recordInst(in, history.TEviction, history.Info,
			fmt.Sprintf("%s is being evicted to make room%s for %s, which waited %s (%d waiting).", v, room, e.prof.Name,
				e.clock.Round(time.Second), len(e.waiters)),
			map[string]any{"victim": v, "for_profile": e.prof.Name, "waited_s": secs(e.clock), "waiters": len(e.waiters),
				"victim_busy": in.inFlight > 0, "in_flight": in.inFlight})
		in.victimOf = e.prof.Name
		if in.inFlight == 0 {
			c.stopFor(in, stopGraceful, "evicted for "+e.prof.Name)
		} else {
			in.state = stDraining
			in.drainInFlight = in.inFlight
			c.log.Info("victim draining", "profile", v, "instance_key", in.key, "entry", e.prof.Name, "reason", "evicted for "+e.prof.Name,
				"in_flight", in.inFlight)
		}
	}
}

// evictables lists the instances evictable for an entry of profile p
// whose clock reads clock (design 8.3), with their eligible nodes at plan
// budgets. named: the load names its nodes (a script), so those of
// no_auto_nodes count too.
func (c *schedCore) evictables(p *core.Profile, clock time.Duration, named bool) []placer.Evictable {
	var out []placer.Evictable
	for _, in := range c.sortedInsts() {
		if !c.evictable(in, clock) || (!named && c.onNoAuto(p, in)) {
			continue
		}
		ev := placer.Evictable{Instance: in.prof.Name, Busy: in.inFlight > 0, LoadDuration: in.loadDuration}
		if in.inFlight == 0 {
			ev.IdleFor = c.now.Sub(in.lastUsed)
		}
		for _, pn := range in.placement.Nodes {
			n, ok := c.node(pn.ID)
			// A node that takes no new load is not offered: evicting its
			// instance would stop a model to make room the node may not use.
			if !ok || !c.eligible(pn.ID) || c.noNewLoad(pn.ID) || (localOnly(p) && !n.Local) {
				continue
			}
			ev.Nodes = append(ev.Nodes, c.candidate(pn.ID, n, c.planBudget(pn.ID, n), false))
		}
		if len(ev.Nodes) > 0 {
			out = append(out, ev)
		}
	}
	return out
}

// onNoAuto: an automatic profile p never evicts an instance that runs on a
// no_auto node, even when the instance also uses other nodes (CR-9 review).
func (c *schedCore) onNoAuto(p *core.Profile, in *inst) bool {
	for _, pn := range in.placement.Nodes {
		if n, ok := c.node(pn.ID); ok && c.autoOff(p, n) {
			return true
		}
	}
	return false
}

// evictable: ready, past its hold, and idle or the entry has been unclaimed
// for at least drain_after.
//
// DESIGN: "unclaimed for at least drain_after" is read as the entry's
// accumulated unclaimed time, the same clock as queue_timeout, which 7.5
// calls "its accumulated unclaimed time". So it pauses while an instance
// is starting, and a returned entry keeps what it had.
func (c *schedCore) evictable(in *inst, clock time.Duration) bool {
	if in.state != stReady || c.now.Sub(in.readyAt) < c.hold(in) {
		return false
	}
	return in.inFlight == 0 || clock >= c.cfg.Defaults.DrainAfter
}

// claimBroken is step 5: a claimed node stopped being eligible (offline,
// gone from the view, quarantined, or the view went stale), or it takes no new
// load any more (paused, held or unplaced after the claim was made): pause
// wins over a claim, and the request is planned again.
//
// DESIGN: 7.1's eligibility includes "budget >= min_share", but a claimed
// node held by a victim has almost no live budget until the victim exits,
// so applying that rule here would drop every claim at once. Step 5 lists
// "offline, quarantined, or the fleet view goes stale", and that is what
// is checked; a node without the room is found by step
// 4's re-fit, which records the empty figure.
func (c *schedCore) claimBroken(e *entry) bool {
	for _, id := range e.claim {
		if _, ok := c.node(id); !ok || !c.eligible(id) || c.noNewLoad(id) {
			return true
		}
	}
	return false
}

// claimSettled: every victim has exited and every claimed node has settled.
func (c *schedCore) claimSettled(e *entry) bool {
	for _, v := range e.victims {
		if in := c.insts[v]; in != nil && in.victimOf == e.prof.Name {
			return false
		}
	}
	for _, id := range e.claim {
		ns := c.ns(id)
		if ns.holder != "" || ns.settle != setNone {
			return false
		}
	}
	return true
}

// claimNodes is a placement's node list for the claimed ids.
func claimNodes(ids []core.NodeID) []core.PlacedNode {
	out := make([]core.PlacedNode, len(ids))
	for i, id := range ids {
		out[i] = core.PlacedNode{ID: id}
	}
	return out
}

// startOnClaim is step 4: place over exactly the claimed nodes at live
// budgets. On failure the observed free figures become the nodes' empty
// figures and the claim is dropped.
func (c *schedCore) startOnClaim(e *entry) bool {
	var cands []placer.Candidate
	for _, id := range e.claim {
		n, _ := c.node(id)
		cands = append(cands, c.candidate(id, n, c.liveBudget(id, n), true))
	}
	pl, err := placer.Place(c.request(e.prof), cands)
	gate := ""
	if err == nil {
		gate = c.reserveGate(e.prof, pl, nil)
	}

	// The victims' release makes the claimed nodes just released: their
	// figures may still show the victims. Keep the claim and decide on the
	// next figures; never refuse, drop the claim or learn an empty figure
	// from a lagging one (seventh review AS1).
	if c.anyJustReleased(core.Placement{Nodes: claimNodes(e.claim)}) && (err != nil || gate != "") {
		return true
	}
	if err == nil && gate == "" {
		c.dropClaim(e) // nodes it does not use are released
		c.deleteEntry(e)
		c.startInstance(e.prof, pl, e.waiters, e)
		return true
	}
	for _, id := range e.claim {
		n, _ := c.node(id)
		ns := c.ns(id)
		ns.emptyClaim, ns.hasClaim = n.FreeMiB, true
	}
	c.log.Info("claimed nodes no longer fit; claim dropped", "profile", e.prof.Name, "instance_key", e.key, "nodes", e.claim)
	c.dropClaim(e)
	return false
}

// dropClaim releases an entry's claim. Victims still draining return to
// ready (and admit their own profile's entry); stopping ones stay so.
func (c *schedCore) dropClaim(e *entry) {
	for _, id := range e.claim {
		if ns := c.nodes[id]; ns != nil && ns.claim == e.prof.Name {
			ns.claim = ""
		}
	}
	victims := e.victims
	e.claim, e.victims, e.stoppedAny = nil, nil, false
	c.changed = true
	for _, v := range victims {
		in := c.insts[v]
		if in == nil || in.victimOf != e.prof.Name {
			continue
		}
		in.victimOf = ""
		if in.state == stDraining && !in.drain { // drain.go: an asked drain goes on
			in.state = stReady
			c.admitEntry(in)
		}
	}
}

// checkTimeout answers an unclaimed entry whose clock passed queue_timeout.
func (c *schedCore) checkTimeout(e *entry) {
	if e.claimed() || e.clock < c.cfg.Defaults.QueueTimeout {
		return
	}
	reason, why := c.waitWhy(e.prof)
	c.occRefused(e, "queue_timeout") // occupied.go
	c.log.Warn("queue timeout", "profile", e.prof.Name, "instance_key", e.key, "waited", e.clock, "reason", string(reason), "detail", why, "waiters", len(e.waiters))
	c.answerEntry(e, err503(reason, fmt.Sprintf("no room for %s within queue_timeout: %s", e.prof.Name, why), queueRetryAfter))
}

// answerEntry fails every waiter of an entry, then drops its claim and
// deletes it. Waiters are answered first so that a victim returning to
// ready cannot admit them.
func (c *schedCore) answerEntry(e *entry, err *Error) {
	c.occRefused(e, "refused: "+string(err.Reason)) // occupied.go; a timeout said so first
	ws := e.waiters
	e.waiters = nil
	c.failAll(ws, err)
	c.dropClaim(e)
	c.deleteEntry(e)
}
