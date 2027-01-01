package scheduler

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

// arrive is design 8.2 steps 2-4 for one request whose model name the
// caller has already resolved (step 1).
func (c *schedCore) arrive(w *waiter) {
	w.id = c.next()
	c.waiters[w.id] = w

	p := c.cfg.Profiles[w.profile]
	if p == nil {
		c.fail(w, errUnknown(c.cfg, w.profile))
		return
	}

	if c.shutdown {
		c.fail(w, err503(ReasonShuttingDown, "the scheduler is shutting down", queueRetryAfter))
		return
	}
	if b, on := c.backoffActive(p.Name); on {
		c.fail(w, err503(ReasonBackoff, fmt.Sprintf("profile %s is backed off after a failed load", p.Name), b.until.Sub(c.now)))
		return
	}
	if in := c.insts[p.Name]; in != nil {
		switch in.state {
		case stReady:
			if in.oneJob() && (in.inFlight > 0 || c.entries[p.Name] != nil) {
				c.queueWaiter(p, w) // script.go: an images instance runs one job at a time
				return
			}
			c.admit(in, w)
			return
		case stStarting:
			in.waiters = append(in.waiters, w)
			if in.benchRun == "" {
				in.benchRun = w.benchRun
			}
			return
		}
	}
	if isScript(p) {
		c.queueWaiter(p, w) // script.go: the script's plan decides in the queue pass
		return
	}
	if why, _, bad := c.localExcluded(p); bad {
		c.fail(w, c.excludedErr(p, why))
		return
	}
	// draining, stopping or no instance: the queue (7.2 capacity check first).
	if err := c.capacity(p); err != nil {
		if e := c.exceedsCapacity(p, err); e != nil {
			c.fail(w, e)
			return
		}
	}
	c.queueWaiter(p, w)
}

// queueWaiter puts w in p's queue entry, making the entry when there is none.
func (c *schedCore) queueWaiter(p *core.Profile, w *waiter) {
	e := c.entries[p.Name]
	if e == nil {
		e = newEntry(p, c.next(), c.now, 0)
		c.entries[p.Name] = e
		e.waiters = append(e.waiters, w)
		var fields []any
		if w.reqID != 0 {
			fields = []any{"request_id", w.reqID}
		}
		c.entryStep(e, StepQueued, StepOK, 0, "", fields...)
	} else {
		e.waiters = append(e.waiters, w)
		c.log.Debug("request joined queue entry", "profile", p.Name, "instance_key", e.key, "alias", w.alias, "waiters", len(e.waiters))
	}
	c.changed = true
}

// newEntry is a queue entry of p. Its key (trace.go) is made here, from its
// creation time and seq: an entry restored with both (requeue) has the key it
// had before, and so has every instance started for it.
func newEntry(p *core.Profile, seq uint64, created time.Time, clock time.Duration) *entry {
	return &entry{prof: p, seq: seq, created: created, clock: clock, key: instanceKey(created, seq)}
}

// localExcluded reports a command profile that cannot run because
// exclude_nodes names the local node, the only one it runs on (excluding
// wins, design 6). It is valid configuration: it is kept and refused until
// the exclusion is lifted. The reason names the exclude_nodes entry, which
// is also returned by itself for the plan (PlanReport.ExcludedBy).
func (c *schedCore) localExcluded(p *core.Profile) (why, by string, bad bool) {
	if localOnly(p) {
		for _, id := range c.sortedNodeIDs() {
			if n, ok := c.node(id); ok && n.Local {
				if e, ex := c.cfg.ExcludedBy(n.ID, n.Hostname); ex {
					return fmt.Sprintf("profile %s is a command profile and runs only on the local node %s, which is excluded by config (exclude_nodes entry %q; excluding wins: change exclude_nodes)",
						p.Name, nodeLabel(id, n), e), e, true
				}
			}
		}
	}

	return "", "", false
}

// pausedNode: an operator paused node n and has not unpaused it (a node whose
// unpause has not reached its agent yet takes load within a heartbeat: it
// is a wait, not a pause).
func (c *schedCore) pausedNode(n core.Node) bool { return n.Paused && !n.UnpausePending }

// excludedErr is the permanent failure for a profile whose only node is
// excluded: no Retry-After, because only a config change fixes it.
func (c *schedCore) excludedErr(p *core.Profile, why string) *Error {
	c.log.Warn("profile runs only on an excluded node", "profile", p.Name, "detail", why)
	return &Error{Status: http.StatusServiceUnavailable, Reason: ReasonNodeExcluded, Message: why}
}

// excludedNote lists the nodes exclude_nodes kept out of a capacity check
// that the profile could otherwise have used, so a "does not fit" is not a
// mystery. Empty when none.
func (c *schedCore) excludedNote(p *core.Profile) string {
	var names []string
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || !c.excluded(n) || !(n.Local || n.Online) || (localOnly(p) && !n.Local) {
			continue
		}
		names = append(names, nodeLabel(id, n))
	}
	out := ""
	if len(names) > 0 {
		out = "; nodes excluded by config and not counted: " + strings.Join(names, ", ")
	}
	var noAuto []string
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || c.excluded(n) || !c.autoOff(p, n) || !(n.Local || n.Online) || (localOnly(p) && !n.Local) {
			continue
		}
		noAuto = append(noAuto, nodeLabel(id, n))
	}
	if len(noAuto) > 0 {
		out += "; nodes in no_auto_nodes (used only when named) and not counted: " + strings.Join(noAuto, ", ")
	}
	return out
}

// exceedsCapacity is the refusal of p when err, capacity's answer, says the
// cluster can never hold it; nil for any other error.
func (c *schedCore) exceedsCapacity(p *core.Profile, err error) *Error {
	var np *placer.NoPlacement
	if !errors.As(err, &np) || np.Reason != placer.ExceedsCapacity {
		return nil
	}
	// Permanent (the config or the cluster must change), so no
	// Retry-After: RetryAfter stays zero and the API omits the header.
	e := &Error{Status: http.StatusServiceUnavailable, Reason: ReasonDoesNotFit,
		Message: fmt.Sprintf("profile %s needs %d MiB (fit rule requires %d MiB) but the cluster can hold at most %d MiB",
			p.Name, np.NeedMiB, np.RequiredMiB, np.CapacityMiB) + c.excludedNote(p)}
	e.NeedMiB, e.RequiredMiB, e.CapacityMiB = np.NeedMiB, np.RequiredMiB, np.CapacityMiB
	c.log.Warn("request can never fit the cluster", "profile", p.Name, "need_mib", np.NeedMiB,
		"required_mib", np.RequiredMiB, "capacity_mib", np.CapacityMiB)
	return e
}

// capacity is the fail-fast check of design 7.2: the need against the plan
// budgets of every node the profile could ever use (the best of them, up to the request's MaxPool),
// counting quarantined and settling nodes. Skipped while the view is
// stale.
func (c *schedCore) capacity(p *core.Profile) error {
	if !c.fresh && !localOnly(p) {
		return nil
	}
	var cands []placer.Candidate
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || !c.reachable(n) || (localOnly(p) && !n.Local) || c.autoOff(p, n) {
			continue
		}
		cands = append(cands, placer.FromNode(n, c.planBudget(id, n)))
	}
	err := placer.CheckCapacity(c.request(p), cands)
	var np *placer.NoPlacement
	if err != nil && !c.marginCounts() && errors.As(err, &np) && np.Reason == placer.ExceedsCapacity && np.RequiredMiB > np.CapacityMiB {
		// tight.go: the margin was not counted, so the shortfall is against
		// what the nodes have alone
		return fmt.Errorf("%w; short by %d MiB even without the margin", err, np.RequiredMiB-np.CapacityMiB)
	}
	return err
}

// admit gives a waiter to a ready instance: in_flight++ and a lease. A
// synthetic waiter (POST /api/load) is simply removed.
func (c *schedCore) admit(in *inst, w *waiter) {
	if in.state != stReady {
		panic(fmt.Sprintf("scheduler: admit to %s instance of %s", in.state, in.prof.Name))
	}
	if w.synthetic {
		c.answer(w, answer{})
		return
	}
	id := c.next()
	c.leases[id] = &lease{id: id, profile: in.prof.Name, iid: in.iid, admitted: c.now}
	in.inFlight++
	in.served++
	in.lastUsed = c.now
	c.answer(w, answer{grant: &grant{ID: id, Addr: instance.AddrOf(in.child), APIKey: instance.APIKeyOf(in.child),
		Profile: in.prof.Name, Alias: w.alias, Gone: in.gone, CutBy: in.cutReader(), Instance: in.iid, InstanceKey: in.key, Session: in.sessionID, ModelFile: in.modelFile(), Nodes: c.leaseNodesOf(in), Family: in.family(), Wire: in.wire()}})
	c.emit(FeedAdmitted, in.prof.Name, func(e *FeedEvent) { e.RequestID = id })
}

// admitEntry deletes the profile's entry, if any, and admits its waiters
// to the instance (design 8.3: on ready, or on return from draining).
func (c *schedCore) admitEntry(in *inst) {
	e := c.entries[in.prof.Name]
	if e == nil {
		return
	}
	if in.oneJob() {
		c.admitOne(in, e) // script.go: one job at a time
		return
	}
	c.servedEntry(e, in, e.waiters)
	c.deleteEntry(e)
	for _, w := range e.waiters {
		c.admit(in, w)
	}
}

// admitOne admits the next waiter of e to the one-job instance in when it has
// nothing in flight (a synthetic waiter takes no job: all of those go at
// once); the rest stay queued in e.
func (c *schedCore) admitOne(in *inst, e *entry) {
	if e.claimed() {
		return
	}
	ws := e.waiters
	for len(e.waiters) > 0 {
		w := e.waiters[0]
		if !w.synthetic && in.inFlight > 0 {
			break
		}
		e.waiters = e.waiters[1:]
		c.admit(in, w)
	}
	if len(e.waiters) == 0 {
		if len(ws) > 0 {
			c.servedEntry(e, in, ws)
		}
		c.deleteEntry(e)
	}
	c.changed = true
}

// cancel is design 8.2 step 5: the client went away while waiting.
func (c *schedCore) cancel(w *waiter) {
	if w.answered || c.waiters[w.id] != w {
		return
	}
	if e := c.entries[w.profile]; e != nil && slices.Contains(e.waiters, w) {
		e.waiters = slices.DeleteFunc(e.waiters, func(x *waiter) bool { return x == w })
		if len(e.waiters) == 0 && !e.claimed() {
			e.endEntry(StepCancelled, "every client left", []*waiter{w})
			c.deleteEntry(e)
		}
	}
	if in := c.insts[w.profile]; in != nil {
		in.waiters = slices.DeleteFunc(in.waiters, func(x *waiter) bool { return x == w })
	}
	c.fail(w, &Error{Status: StatusClientClosed, Reason: ReasonClientGone, Message: "client disconnected while waiting"})
	c.changed = true
}

// release ends an admitted request.
func (c *schedCore) release(id uint64) {
	l := c.leases[id]
	if l == nil {
		return
	}
	delete(c.leases, id)
	c.noteRunLength(l) // drain.go
	c.emit(FeedFinished, l.profile, func(e *FeedEvent) { e.RequestID = id })
	in := c.instByIID(l.iid)
	if in == nil {
		return
	}
	in.inFlight--
	in.lastUsed = c.now
	if in.state == stReady && in.oneJob() && in.inFlight == 0 {
		c.admitEntry(in) // script.go: the next job
	}
	if in.state == stDraining && in.inFlight == 0 {
		if in.victimOf == "" { // drain.go: drained on request
			c.stopFor(in, stopGraceful, "admin")
		} else {
			c.stopFor(in, stopGraceful, "evicted for "+in.victimOf)
		}
	}
	c.changed = true
}

func (c *schedCore) deleteEntry(e *entry) {
	c.occEnd(e) // occupied.go: started, refused or cancelled
	c.stepDropped(e)
	if c.entries[e.prof.Name] == e {
		delete(c.entries, e.prof.Name)
	}
	for _, id := range e.claim {
		if ns := c.nodes[id]; ns != nil && ns.claim == e.prof.Name {
			ns.claim = ""
		}
	}
	c.changed = true
}
