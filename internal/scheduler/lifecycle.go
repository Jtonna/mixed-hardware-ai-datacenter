package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

const (
	stopGraceful = instance.StopGraceful
	stopKill     = instance.StopKill
)

// startInstance holds the placement's node and creates the instance of a
// command profile in starting (8.3 steps 1 and 4), then launches its child.
// A script profile starts in startScript (script.go).
func (c *schedCore) startInstance(p *core.Profile, pl core.Placement, waiters []*waiter, e *entry) {
	if c.insts[p.Name] != nil {
		panic(fmt.Sprintf("scheduler: second instance for %s", p.Name))
	}
	in := &inst{iid: c.next(), key: e.key, prof: p, state: stStarting, phase: phLaunching, placement: pl,
		created: c.now, waiters: waiters, entryCreated: e.created, entrySeq: e.seq, entryClock: e.clock,
		gone: make(chan struct{}), cutBy: new(atomic.Pointer[Error])}
	for _, w := range waiters {
		if w.benchRun != "" {
			in.benchRun = w.benchRun
			break
		}
	}
	for _, n := range pl.Nodes {
		ns := c.ns(n.ID)
		switch {
		case ns.holder != "":
			panic(fmt.Sprintf("scheduler: node %s placed for %s but held by %s", n.ID, p.Name, ns.holder))
		case ns.claim != "" && ns.claim != p.Name:
			panic(fmt.Sprintf("scheduler: node %s placed for %s but claimed by %s", n.ID, p.Name, ns.claim))
		case ns.settle != setNone:
			panic(fmt.Sprintf("scheduler: node %s placed for %s while %s", n.ID, p.Name, ns.settle))
		case ns.projecting != 0: // helperpass.go: a node of a running helper job is not free
			panic(fmt.Sprintf("scheduler: node %s placed for %s while helper job %d runs there", n.ID, p.Name, ns.projecting))
		case c.quarantined(n.ID):
			panic(fmt.Sprintf("scheduler: node %s placed for %s while quarantined", n.ID, p.Name))
		}
		ns.holder = p.Name
		ns.claim = ""
		ns.heldChanged = c.now
	}
	c.insts[p.Name] = in
	c.recordBaseFree(in) // reserve.go
	c.changed = true
	c.emitState(in, RunningStarting)
	c.logPlacement(in)
	c.noteTight(in) // tight.go: a WARN line for a tight fit

	if c.agents && c.loadGate != nil {
		if err := c.loadGate(); err != nil {
			c.failLoad(in, err.Error(), nil, false)
			return
		}
	}

	c.checkGated(in)
	c.launch(in)
}

// returnInst is design 7.5's "returned": straight to absent, nodes released
// without settling, waiters back into the profile's entry with its original
// creation time and accumulated clock.
func (c *schedCore) returnInst(in *inst, reason string) {
	c.log.Info("instance returned", "profile", in.prof.Name, "instance_key", in.key, "reason", reason, "nodes", nodeIDStrings(in.nodeIDs()),
		"waiters", len(in.waiters))
	ws := in.waiters
	in.waiters = nil
	c.removeInst(in, false)
	c.requeue(in, ws)
}

// requeue puts waiters back into the profile's queue entry, restoring the
// entry that started the instance.
func (c *schedCore) requeue(in *inst, ws []*waiter) {
	if len(ws) == 0 {
		return
	}
	e := c.entries[in.prof.Name]
	if e == nil {
		e = newEntry(in.prof, in.entrySeq, in.entryCreated, in.entryClock)
		c.entries[in.prof.Name] = e
	}
	e.waiters = append(e.waiters, ws...)
	c.changed = true
}

// launch starts the child of a command profile.
func (c *schedCore) launch(in *inst) {
	p := *in.prof
	in.loadTimeout, _ = c.cfg.EffectiveLoadTimeout(&p)
	c.effects = append(c.effects, effStart{iid: in.iid, spec: instance.StartSpec{
		Build:       func(port int) ([]string, error) { return instance.ExpandCommand(p.Cmd, port) },
		HealthPath:  p.CheckEndpoint, // "": /health
		ReadMemory:  true,
		Profile:     p.Name,
		InstanceID:  in.iid,
		InstanceKey: in.key,
	}})
}

func (c *schedCore) childStarted(iid uint64, ch instance.Child, err error) {
	in := c.instByIID(iid)
	if in == nil || in.phase != phLaunching {
		if ch != nil {
			c.effects = append(c.effects, effStop{iid: iid, child: ch, mode: stopKill})
		}
		return
	}
	if err != nil {
		if in.state == stStopping {
			c.removeInst(in, false)
			return
		}
		if node, ok := devicesReadRefusal(err); ok {
			// Not a failed load (contract 6.2): the host's agent reads its
			// devices again after an abandoned read. The node takes no new
			// load for a moment and the request is planned again, with no
			// backoff, no quarantine and no history.
			c.log.Info("host launch refused: the node's agent is reading its devices; planning again", "profile", in.prof.Name, "instance_key", in.key,
				"node", node, "message", err.Error(), "hold", devicesReadHold)
			c.ns(node).agentHold = c.now.Add(devicesReadHold)
			c.returnInst(in, "host launch refused: the node is reading its devices")
			return
		}
		c.failLoad(in, "starting the child: "+err.Error(), nil, true)
		return
	}
	in.child, in.childRan, in.argv = ch, true, ch.Argv()
	if lf, ok := ch.(instance.LogFiler); ok {
		in.logFile = lf.LogFile()
	}
	attrs := []any{"profile", in.prof.Name, "instance_key", in.key, "pid", ch.PID(), "port", ch.Port()} // the command line is in GET /running
	if in.logFile != "" {
		attrs = append(attrs, "log_file", in.logFile)
	}
	c.log.Info("child started", attrs...)
	c.beginLoad(in)
	if in.state == stStopping {
		c.finishLoad(in, LoadCancelled, cancelReason(in.stopReason))
		c.effects = append(c.effects, effStop{iid: in.iid, child: ch, mode: in.stopMode})
		return
	}
	in.phase = phLoading
	in.loadDL = c.now.Add(in.loadTimeout)
	in.nextLoadLog = c.now.Add(loadLogEvery)
	c.changed = true
}

func (c *schedCore) healthy(iid uint64, err error) {
	in := c.instByIID(iid)
	if in == nil || in.state != stStarting || in.phase != phLoading || err != nil {
		return // exits and timeouts arrive as their own events
	}
	in.state, in.phase = stReady, phRunning
	if in.workers {
		c.effects = append(c.effects, effWorkersLoaded{iid: in.iid}) // agents.go: the launches are read slower now
	}
	c.finishLoad(in, LoadReady, "")
	in.readyAt, in.lastUsed = c.now, c.now
	in.loadDuration = c.now.Sub(in.created)
	delete(c.backoffs, in.prof.Name) // reset when the profile next reaches ready

	c.scriptMeasureReady(in) // measure.go
	for _, n := range in.placement.Nodes {
		ns := c.ns(n.ID)
		ns.hasClaim = false                       // forgotten when a load on the node succeeds
		ns.quarLevel = 0                          // the next quarantine starts at the first level (nothing else resets it)
		c.noteLastFile(n.ID, lastFileOf(in.prof)) // its file is now likely in the node's cache (lastfile.go)
	}
	c.emitState(in, RunningReady)
	c.log.Info("instance ready", "profile", in.prof.Name, "instance_key", in.key, "load_duration", in.loadDuration, "waiters", len(in.waiters))
	ws := in.waiters
	in.waiters = nil
	for _, w := range ws {
		if in.oneJob() && !w.synthetic && in.inFlight > 0 {
			c.queueWaiter(in.prof, w) // script.go: one job at a time; the rest wait in the queue
			continue
		}
		c.admit(in, w)
	}
	c.admitEntry(in)
	c.changed = true
}

// stopInst moves an instance to stopping. Without a child (its helpers start) it
// goes straight to absent and its nodes are released without settling.
// Waiters are the caller's business.
func (c *schedCore) stopInst(in *inst, mode instance.StopMode) {
	if in.victimOf != "" {
		if e := c.entries[in.victimOf]; e != nil {
			e.stoppedAny = true
			if !slices.Contains(e.evicted, in.prof.Name) {
				e.evicted = append(e.evicted, in.prof.Name)
			}
		}
	}
	if in.state == stStopping {
		if mode == stopKill && in.stopMode != stopKill {
			in.stopMode = stopKill
			if in.child != nil {
				c.effects = append(c.effects, effStop{iid: in.iid, child: in.child, mode: stopKill})
			}
		}
		return
	}
	if in.phase == phWorkers {
		c.removeInst(in, false)
		return
	}
	if in.phase == phLoading {
		c.effects = append(c.effects, effCancelHealth{iid: in.iid})
	}
	if in.state == stStarting && in.loadActive() {
		if in.stopReason == "node loss" {
			c.finishLoad(in, LoadFailed, "a worker node was lost during the load")
		} else {
			c.finishLoad(in, LoadCancelled, cancelReason(in.stopReason))
		}
	}
	in.state, in.stopMode = stStopping, mode
	c.changed = true
	c.log.Info("instance stopping", "profile", in.prof.Name, "instance_key", in.key, "reason", c.stopReasonOf(in), "mode", modeName(mode), "in_flight", in.inFlight)
	c.emitState(in, RunningStopping)
	if in.child != nil {
		c.effects = append(c.effects, effStop{iid: in.iid, child: in.child, mode: mode})
	}
}

// removeInst makes the instance absent and releases its nodes; settle says
// whether a child ran on them (then they settle, 7.1).
func (c *schedCore) removeInst(in *inst, settle bool) {
	if len(in.waiters) > 0 {
		panic(fmt.Sprintf("scheduler: removing %s with %d waiters", in.prof.Name, len(in.waiters)))
	}
	if in.phase == phLoading && in.state == stStarting {
		c.effects = append(c.effects, effCancelHealth{iid: in.iid})
	}
	if in.victimOf != "" {
		if e := c.entries[in.victimOf]; e != nil {
			e.stoppedAny = true // gone counts as stopped (8.3 step 6)
			e.victims = slices.DeleteFunc(e.victims, func(v string) bool { return v == in.prof.Name })
		}
	}
	if in.script != nil {
		c.endScriptCycle(in) // measure.go: the cycle's peaks go into the script's measurements
	}
	// workers launched or a child ran: something of ours may have held
	// memory on the nodes even without a settling release (AS2)
	mayHeld := in.workers || in.childRan
	for _, n := range in.placement.Nodes {
		if ns := c.nodes[n.ID]; mayHeld && ns != nil && ns.holder == in.prof.Name {
			ns.releasedAt, ns.expectStop = c.now, in.workers && !n.Local
		}
		c.releaseNode(n.ID, in.prof.Name, settle)
	}
	c.stopWorkers(in) // agents.go: after the child has exited (or none ran)
	if in.gone != nil {
		close(in.gone) // the leases of its requests end
		in.gone = nil
	}
	delete(c.insts, in.prof.Name)
	c.keys.retire(in.iid, c.now) // keymask.go: masked for a grace period yet
	c.changed = true
	c.finishLoad(in, LoadCancelled, cancelReason(in.stopReason)) // only if still open
	if in.childRan {
		var loadedFor time.Duration
		if !in.readyAt.IsZero() {
			loadedFor = c.now.Sub(in.readyAt)
		}
		c.log.Info("instance stopped", "profile", in.prof.Name, "instance_key", in.key, "reason", c.stopReasonOf(in), "loaded_for", loadedFor,
			"requests_served", in.served, "exit", in.exit)
		if !in.readyAt.IsZero() {
			c.historyUnloaded(in)
		}
	}
	c.emitState(in, RunningStopped)
}

func (c *schedCore) releaseNode(id core.NodeID, holder string, settle bool) {
	ns := c.ns(id)
	if ns.holder != holder {
		return
	}
	ns.holder = ""
	ns.heldChanged = c.now
	if !settle {
		return
	}
	n, _ := c.node(id)
	ns.releasedAt = c.now
	ns.settle, ns.settleAt = setWaiting, c.now.Add(n.Settle)
	ns.failLog = false
	ns.fetched = nil
}

func (c *schedCore) exited(iid uint64, st instance.ExitStatus, workers []WorkerReport) {
	in := c.instByIID(iid)
	if in == nil || in.child == nil {
		return
	}
	in.exit = st.String()
	if h := in.placement.Host; h != "" && !st.Requested {
		// a script role ended by its node's memory watchdog or the OOM killer
		c.noteScriptKill(in, h, hostExitInfo(st))
	}
	// The host program ends within milliseconds when a worker goes away, so
	// its exit is often seen before the worker's. When a worker launch ended
	// by itself, that is the failure, not the host's abort.
	if r := ownWorkerExit(workers); r != nil && in.workers && in.state != stStopping {
		c.workerEndedInstance(in, *r, st)
		return
	}
	switch in.state {
	case stStarting:
		c.failLoad(in, "child exited during load: "+st.String(), st.Tail, true)
	default:
		if in.state != stStopping {
			c.log.Error("instance exited unexpectedly", "profile", in.prof.Name, "instance_key", in.key, "exit", in.exit, "in_flight", in.inFlight)
			c.recordInst(in, history.TChildExited, history.Error,
				fmt.Sprintf("The %s child exited while the instance was %s (%s) with %d requests in flight.", in.prof.Name, in.state, in.exit, in.inFlight),
				map[string]any{"exit": in.exit, "state": in.state.String(), "in_flight": in.inFlight, "requests_served": in.served})
			in.stopReason = "child exited"
		}
		// ready or draining: in-flight requests fail on their own (the
		// connection is gone); stopping: the stop completed.
		c.removeInst(in, true)
	}
}

// failLoad is design 8.4's load failure: waiters get 502 with the child's
// output tail, the profile is backed off, the instance stops. gone says
// no process exists any more (it exited, or Start failed); the nodes then
// settle only if a child ran on them.
func (c *schedCore) failLoad(in *inst, msg string, tail []string, gone bool) {
	c.failLoadMode(in, msg, tail, gone, stopGraceful)
}

// failLoadMode is failLoad with the way the child is stopped.
func (c *schedCore) failLoadMode(in *inst, msg string, tail []string, gone bool, mode instance.StopMode) {
	if tail == nil && in.child != nil {
		tail = in.child.Tail(failureTailLines)
	}
	tail = maskLines(tail, launchKeys(in)) // keymask.go
	msg = MaskKeys(msg, launchKeys(in))
	if len(tail) > failureTailLines {
		tail = tail[len(tail)-failureTailLines:]
	}
	c.log.Error("load failed", "profile", in.prof.Name, "instance_key", in.key, "reason", msg, "exit", in.exit,
		"waiters", len(in.waiters), "last_lines", strings.Join(lastLines(tail, 10), " | "))
	if in.stopReason == "" {
		in.stopReason = "load failed"
	}
	c.finishLoad(in, LoadFailed, msg)
	ws := in.waiters
	in.waiters = nil
	c.failAll(ws, err502(fmt.Sprintf("loading %s failed: %s", in.prof.Name, msg), tail))
	c.startBackoff(in.prof.Name)
	switch {
	case gone:
		c.removeInst(in, in.childRan)
	case in.child != nil || in.phase == phLaunching:
		c.stopInst(in, mode)
	default:
		c.removeInst(in, false)
	}
}

// logPlacement logs the placement chosen for a new instance.
func (c *schedCore) logPlacement(in *inst) {
	need, measured := c.need(in.prof).MiB, true
	budgets := make([]int, len(in.placement.Nodes))
	for i, n := range in.placement.Nodes {
		budgets[i] = n.BudgetMiB
	}
	c.log.Info("placement chosen", "profile", in.prof.Name, "instance_key", in.key, "nodes", nodeIDStrings(in.nodeIDs()), "budgets", budgets,
		"need_mib", need, "measured", measured, "waiters", len(in.waiters))
	c.historyPlacement(in, budgets, need, measured) // trace.go
}

func nodeIDStrings(ids []core.NodeID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

func modeName(m instance.StopMode) string {
	if m == stopKill {
		return "kill"
	}
	return "graceful"
}

func lastLines(lines []string, n int) []string {
	if len(lines) > n {
		return lines[len(lines)-n:]
	}
	return lines
}

// stopFor stops an instance and remembers why (the first reason wins), so
// the "instance stopping" and "instance stopped" lines can say.
func (c *schedCore) stopFor(in *inst, mode instance.StopMode, reason string) {
	if in.stopReason == "" {
		in.stopReason = reason
	}
	c.stopInst(in, mode)
}

// stopReasonOf is the recorded reason, else "evicted for X" for a victim.
func (c *schedCore) stopReasonOf(in *inst) string {
	switch {
	case in.stopReason != "":
		return in.stopReason
	case in.victimOf != "":
		return "evicted for " + in.victimOf
	}
	return "unspecified"
}
