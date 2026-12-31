package scheduler

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// When the reservation gate (reserve.go) refuses the placement the placer
// found, the request waits only if waiting can help: something of ours
// holds, loads, drains, claims or settles on a node the profile could use,
// or such a node is paused or may come back with other figures. Otherwise
// the nodes stay as they are, the request would wait until queue_timeout
// for nothing, and it is refused at once (the live finding after 0.1.6:
// with the reservation settings on, a forced profile that can never fit
// was queued where the defaults refuse it).

// gateNeverFits is the refusal of p after the gate refused placement pl,
// when waiting cannot help; nil when it can (the request waits).
func (c *schedCore) gateNeverFits(p *core.Profile, pl core.Placement) *Error {
	if len(pl.Nodes) == 0 || c.waitCanHelp(p) {
		return nil
	}
	rows, ok := c.memoryRows(p, pl, map[string]bool{p.Name: true})
	if !ok {
		return nil
	}
	var short []string
	take, has := 0, 0
	for _, r := range rows {
		take, has = take+r.WillTakeMiB+c.counted(r.MarginMiB), has+r.AvailableMiB
		if c.rowShort(r) > 0 {
			short = append(short, c.shortRowText(r))
		}
	}
	if len(short) == 0 {
		return nil
	}
	e := err503(ReasonDoesNotFit, fmt.Sprintf("profile %s does not fit by the memory reservation rule: %s; nothing of ours is loaded, loading or claimed there and no node can come back, so waiting cannot help",
		p.Name, strings.Join(short, "; "))+c.excludedNote(p), queueRetryAfter) // memory taken by others may come back
	e.NeedMiB, e.CapacityMiB = take, has
	return e
}

// shortRowText says how row r falls short. With the margin not counted
// (tight.go) it says so, and the shortfall is against available alone.
func (c *schedCore) shortRowText(r PlanMemoryNode) string {
	if !c.marginCounts() {
		return fmt.Sprintf("node %s would take %d MiB but has %d MiB available (headroom kept); short by %d MiB on %s even without the margin",
			r.Node, r.WillTakeMiB, r.AvailableMiB, c.rowShort(r), r.Node)
	}
	return fmt.Sprintf("node %s would take %d MiB + margin %d MiB (%s) but has %d MiB available; short by %d MiB",
		r.Node, r.WillTakeMiB, r.MarginMiB, r.MarginRule, r.AvailableMiB, -r.RemainsMiB)
}

// waitCanHelp reports whether something can change on the nodes p could
// use, as the capacity check counts them. A node that is not free holds,
// loads, drains, is claimed, settles or is paused; one something of ours left
// recently may still show another figure (justReleased). Without a fresh
// view nothing is decided.
func (c *schedCore) waitCanHelp(p *core.Profile) bool {
	if !c.fresh {
		return true
	}
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		// as the capacity check: an unreachable node is not counted
		if !ok || c.excluded(n) || !c.reachable(n) || (localOnly(p) && !n.Local) || c.autoOff(p, n) {
			continue
		}
		if !c.eligible(id) || n.FreeUnknown || c.unplaced[id] != "" || !c.isFree(id) || c.justReleased(id) {
			return true
		}
	}
	return false
}

// releaseGrace is how long a node's figure may still show what an instance
// of ours released there held, when free_average_window is 0.
const releaseGrace = 30 * time.Second

// justReleased: something of ours left node id recently, within
// free_average_window (or releaseGrace when that is 0). Its figure may still
// show the old load (heartbeat lag, or a worker that has not returned its
// buffers yet), so it may still change: the fifth review's FB1, the
// benchmark pattern of unloading and at once loading the next model.
//
// The window is the upper bound. A reading certainly measured after the
// memory came back ends it early (eighth review ES2, ninth review NB1):
//   - when the release left worker launches on the node, only once the
//     view has seen a launch end there after the release and has received
//     two readings since (the first may have been measured before the
//     stop; the agent's busy state follows the stop within 1 s, contract
//     6.14);
//   - otherwise (nothing to stop there, or a local node), a reading
//     received after the release, the node's settle time and two
//     heartbeat intervals (freshAfter).
//
// A view that reports no reading times (fleet membership) waits for the
// window.
func (c *schedCore) justReleased(id core.NodeID) bool {
	end, ok := c.releaseWindowEnd(id)
	if !ok || !c.now.Before(end) {
		return false
	}
	n, _ := c.node(id)
	if c.nodes[id].expectStop {
		return n.StopSeenAt.Before(c.nodes[id].releasedAt) || n.StopSeenAt.IsZero() || n.FiguresSinceStop < 2
	}
	return !n.FigureAt.After(c.freshAfter(id))
}

// agentHeartbeat is the agents' heartbeat interval (pool.HeartbeatEvery).
const agentHeartbeat = 2 * time.Second

// releaseWindowEnd is when node id's just-released window ends; ok is false
// when the node is held, excluded, or nothing that ran has left it.
func (c *schedCore) releaseWindowEnd(id core.NodeID) (time.Time, bool) {
	ns := c.nodes[id]
	if ns == nil || ns.holder != "" || ns.releasedAt.IsZero() {
		return time.Time{}, false
	}
	// An excluded node takes no load: nothing waits for its figures (the
	// exclusion refuses a profile that forces it, at once).
	if n, ok := c.node(id); ok && c.excluded(n) {
		return time.Time{}, false
	}
	w := c.cfg.Defaults.FreeAverageWindow
	if w <= 0 {
		w = releaseGrace
	}
	return ns.releasedAt.Add(w), true
}

// freshAfter is the time after which a reading of node id counts as fresh
// when no worker stop is to be seen there: the release plus the node's
// settle time plus two heartbeat intervals (settle may be 0).
func (c *schedCore) freshAfter(id core.NodeID) time.Time {
	n, _ := c.node(id)
	return c.nodes[id].releasedAt.Add(n.Settle + 2*agentHeartbeat)
}

// watchFigures tells a FigureWatch view which nodes the queue waits on for
// a fresh reading, when that changes.
func (c *schedCore) watchFigures() {
	fw, ok := c.view.(FigureWatch)
	if !ok {
		return
	}
	want := map[core.NodeID]time.Time{}
	if len(c.entries) > 0 {
		for _, id := range c.sortedNodeIDs() {
			if c.justReleased(id) {
				want[id] = c.nodes[id].releasedAt // notify on each reading or launch end after it
			}
		}
	}
	if maps.Equal(want, c.wantFig) {
		return
	}
	c.wantFig = want
	fw.WantFigures(maps.Clone(want))
}

// evictWaits: an eviction for p on placement pl with victims passes the
// reservation gate only because a node's average free figure is left out
// for a while after a release (avgStale). Once the average counts again the
// same check may refuse, after the victims are gone. The eviction waits
// until the decision no longer depends on that (ninth review: no eviction
// for a request then refused).
//
// The hold is bounded (tenth review): since is when it began for the queued
// entry (zero: not yet). Load and unload churn on a node keeps moving its
// heldChanged, so its average may stay left out for longer than the
// request's load timeout; one window after the hold began the eviction goes
// ahead as without this check (evictHoldEnd is a deadline).
func (c *schedCore) evictWaits(p *core.Profile, pl core.Placement, victims []string, since time.Time) bool {
	if !c.cfg.Defaults.PlacementUsesReserved {
		return false
	}
	if end, ok := c.evictHoldEnd(since); ok && !c.now.Before(end) {
		return false
	}
	stale := false
	for _, pn := range pl.Nodes {
		stale = stale || c.avgStale(pn.ID)
	}
	if !stale {
		return false
	}
	c.avgAlways = true
	defer func() { c.avgAlways = false }()
	return c.reserveGate(p, pl, victims) != ""
}

// evictHoldEnd is when an evictWaits hold that began at since ends: one
// average window later. ok is false when no hold began.
func (c *schedCore) evictHoldEnd(since time.Time) (time.Time, bool) {
	if since.IsZero() {
		return time.Time{}, false
	}
	return since.Add(c.cfg.Defaults.FreeAverageWindow), true
}

// anyJustReleased: a node of pl was just released (justReleased).
func (c *schedCore) anyJustReleased(pl core.Placement) bool {
	for _, pn := range pl.Nodes {
		if c.justReleased(pn.ID) {
			return true
		}
	}
	return false
}
