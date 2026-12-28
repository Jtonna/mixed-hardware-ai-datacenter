package scheduler

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// knownView is a scriptView that also knows machines of the previous run
// whose agents have not registered again (the pool's KnownAbsent).
type knownView struct {
	*scriptView
	absent []KnownAbsentNode
}

func (v *knownView) KnownAbsent() []KnownAbsentNode { return v.absent }

// pinnedScript names node d with fleet.node, as profiles/single.star does
// with a pinned node.
const pinnedScript = `
def plan(req, fleet):
    n = fleet.node("d")
    r = role(n, engine("fake"), program = "serve", args = ["--port", PORT],
             needs = mem(device_mib = 2000, ram_mib = 500), name = "serve")
    return plan([r], api = "chat", health = "/health", ready_timeout_s = 120)
`

// launchedOn says whether a generic launch went to node id.
func launchedOn(h *harness, id core.NodeID) bool {
	for _, g := range h.generics {
		if g.Node == id {
			return true
		}
	}
	return false
}

// notNowWaits: the request is not answered, nothing is launched on d, and
// the entry waits with a reason that names d's state.
func notNowWaits(t *testing.T, h *harness, w *waiter, state string) {
	t.Helper()
	h.pending(w)
	if launchedOn(h, "d") {
		t.Fatalf("launched on d while it takes no new load")
	}
	e := h.entry("s")
	if e.script == nil || e.script.running || !strings.Contains(e.script.notNowWhy, state) {
		t.Fatalf("entry script %+v, want a not-now wait on %q", e.script, state)
	}
}

// The live finding: node d is in a projection pass when the request
// comes, the pass ends (d settles: its figures are read again after the
// pass's launch ended), and the plan's re-run names d while it settles.
// The request waits (it was refused "no node" before), and once d's
// figures come the plan runs and the load starts.
func TestScriptNotNow_ProjectionPassThenSettling(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", pinnedScript)
	if h.c.proj.passes == nil {
		h.c.proj.passes = map[uint64]*projPass{}
	}
	h.c.proj.passes[7] = &projPass{job: 7, profile: "other", nodes: []core.NodeID{"d"}, started: h.clk.Now()}
	h.c.ns("d").projecting = 7
	w := h.request("s")
	h.pending(w)
	if launchedOn(h, "d") {
		t.Fatal("launched on d during the pass")
	}
	// the pass ends: released by the pass, its launch's stop not seen yet
	ns := h.c.ns("d")
	ns.projecting = 0
	delete(h.c.proj.passes, 7)
	ns.passEnded, ns.releasedAt, ns.expectStop, ns.heldChanged = h.clk.Now(), h.clk.Now(), true, h.clk.Now()
	h.viewChanged()
	if !h.c.passSettling("d") {
		t.Fatal("d is not settling after the pass")
	}
	h.advance(scriptReplan + time.Second) // the plan is run again while d settles
	notNowWaits(t, h, w, "settling after a projection pass")
	// fleet.nodes() leaves d out, fleet.node("d") says why: the same facts
	var listed, notNow bool
	for _, f := range h.c.scriptHostNodes() {
		if f.ID == "d" {
			listed, notNow = true, f.NotNow != ""
		}
	}
	if !listed || !notNow {
		t.Fatalf("d in the script's facts: listed %v not now %v", listed, notNow)
	}
	// the pass's launch is seen ended and two readings follow
	h.view.modify("d", func(n *core.Node) { n.StopSeenAt, n.FiguresSinceStop = h.clk.Now(), 2 })
	h.viewChanged()
	if h.c.passSettling("d") {
		t.Fatal("d still settling")
	}
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d once it settled\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
}

// After a launch there was refused, d is held for a few seconds
// (agentHold): the request waits and starts when the hold ends.
func TestScriptNotNow_HeldAfterALaunch(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", pinnedScript)
	h.c.ns("d").agentHold = h.clk.Now().Add(pausedRefusalHold)
	w := h.request("s")
	notNowWaits(t, h, w, "held after a refused or unconfirmed launch")
	h.advance(pausedRefusalHold + scriptReplan)
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d after the hold\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
}

// After a scheduler restart, d's agent has not registered again: d is a
// machine of the previous run (KnownAbsent), not a node of the view. The
// request waits; d registers; the load starts.
func TestScriptNotNow_ReRegisterAfterRestart(t *testing.T) {
	h, sv := scriptHarness(t)
	d, _ := h.view.get("d")
	df := sv.facts["d"]
	h.view.remove("d")
	delete(sv.facts, "d")
	kv := &knownView{scriptView: sv, absent: []KnownAbsentNode{{ID: "d", Name: "d"}}}
	h.c.view = kv
	h.viewChanged()
	h.scripted("s", pinnedScript)
	w := h.request("s")
	notNowWaits(t, h, w, notNowAbsent)
	// the agent registers again
	kv.absent = nil
	sv.facts["d"] = df
	h.view.set(d)
	h.viewChanged()
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d after it registered\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
}

// A node that leaves the fleet while a request waits for it (the owner
// removes it, its agent leaves) is answered as kind llama answers an
// absent forced node: it waits until forced_node_grace from the leaving,
// then 503 forced_unavailable "absent", the node named, never "the script
// failed (invalid): no node". One back within the grace is used. A name
// never known is "no node" at once (TestScriptNotNow_UnknownNameRefused).
func TestScriptNotNow_NodeRemovedWhileWaiting(t *testing.T) {
	grace := func(h *harness) time.Duration { return h.cfg.Defaults.ForcedNodeGrace }
	absentErr := func(t *testing.T, h *harness, w *waiter) {
		t.Helper()
		e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if !strings.Contains(e.Message, "node d named by the script is absent") || strings.Contains(e.Message, "invalid") || e.RetryAfter == 0 {
			t.Fatalf("%s (retry %v)", e.Message, e.RetryAfter)
		}
	}
	t.Run("a known machine removed", func(t *testing.T) {
		h, sv := scriptHarness(t)
		h.view.remove("d")
		delete(sv.facts, "d")
		kv := &knownView{scriptView: sv, absent: []KnownAbsentNode{{ID: "d", Name: "d"}}}
		h.c.view = kv
		h.viewChanged()
		h.scripted("s", pinnedScript)
		h.advance(10 * time.Second)
		w := h.request("s")
		notNowWaits(t, h, w, notNowAbsent)
		kv.absent = nil // removed: its clock runs on from the start
		h.viewChanged()
		h.advance(grace(h) - 10*time.Second - time.Second)
		h.pending(w)
		h.advance(time.Second)
		absentErr(t, h, w)
	})
	t.Run("a registered node removed while held", func(t *testing.T) {
		h, sv := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.c.ns("d").agentHold = h.clk.Now().Add(time.Hour)
		w := h.request("s")
		notNowWaits(t, h, w, "held after")
		h.view.remove("d")
		delete(sv.facts, "d")
		h.viewChanged()
		h.advance(grace(h) - time.Second)
		h.pending(w)
		// a request that arrives now waits the rest of the same grace
		w2 := h.request("s")
		h.pending(w2)
		h.advance(time.Second)
		absentErr(t, h, w)
		absentErr(t, h, w2)
	})
	t.Run("back within the grace", func(t *testing.T) {
		h, sv := scriptHarness(t)
		h.scripted("s", pinnedScript)
		d, _ := h.view.get("d")
		df := sv.facts["d"]
		h.c.ns("d").agentHold = h.clk.Now().Add(time.Second)
		w := h.request("s")
		h.view.remove("d")
		delete(sv.facts, "d")
		h.viewChanged()
		h.advance(grace(h) / 2)
		h.pending(w)
		sv.facts["d"] = df
		h.view.set(d)
		h.viewChanged()
		if !launchedOn(h, "d") {
			t.Fatalf("no launch on d once it was back\ntrace:\n%s", strings.Join(h.trace, "\n"))
		}
	})
}

// A named node that is offline, or goes offline while the request waits,
// ends the wait after forced_node_grace with the forced-node fail-fast of
// kind llama (503 forced_unavailable, Retry-After, the node named, a
// refusal in the history), never a silent queue_timeout; one back within
// the grace is used. A forced kind llama profile on the same node fails
// at the same moment with the same status and reason.
func TestScriptNotNow_OfflineFailsAfterTheForcedGrace(t *testing.T) {
	grace := func(h *harness) time.Duration { return h.cfg.Defaults.ForcedNodeGrace }
	offline := func(h *harness, on bool) {
		h.view.modify("d", func(n *core.Node) { n.Online = !on })
		h.viewChanged()
	}
	goneErr := func(t *testing.T, h *harness, w *waiter) {
		t.Helper()
		e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if !strings.Contains(e.Message, "node d named by the script is offline") || !strings.Contains(e.Message, "instead of waiting for queue_timeout") || e.RetryAfter == 0 {
			t.Fatalf("%s (retry %v)", e.Message, e.RetryAfter)
		}
		if r, ok := h.c.lastRefusal["s"]; !ok || r.Reason != string(ReasonForcedUnavailable) {
			t.Fatalf("no refusal recorded: %+v", h.c.lastRefusal)
		}
	}
	t.Run("offline before the request", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.llama("forced", 1000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
		offline(h, true)
		w, wf := h.request("s"), h.request("forced")
		notNowWaits(t, h, w, "offline")
		h.pending(wf)
		h.advance(grace(h) - time.Second)
		h.pending(w)
		h.pending(wf)
		h.advance(time.Second)
		goneErr(t, h, w)
		ef := h.failed(wf, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if ef.RetryAfter == 0 {
			t.Fatal("kind llama: no Retry-After")
		}
		// offline for longer than the grace: refused as soon as the script ran
		w = h.request("s")
		goneErr(t, h, w)
	})
	t.Run("goes offline while the request waits", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.c.ns("d").agentHold = h.clk.Now().Add(time.Hour) // takes no new load: waits
		w := h.request("s")
		notNowWaits(t, h, w, "held after")
		h.advance(10 * time.Second)
		offline(h, true)
		notNowWaits(t, h, w, "offline")
		h.advance(grace(h) - time.Second)
		h.pending(w)
		h.advance(time.Second)
		goneErr(t, h, w)
	})
	t.Run("back within the grace", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		offline(h, true)
		w := h.request("s")
		notNowWaits(t, h, w, "offline")
		h.advance(grace(h) / 2)
		offline(h, false)
		if !launchedOn(h, "d") {
			t.Fatalf("no launch on d once it was back\ntrace:\n%s", strings.Join(h.trace, "\n"))
		}
		h.pending(w) // loading, not refused
	})
	t.Run("a known machine that does not register again", func(t *testing.T) {
		h, sv := scriptHarness(t)
		h.view.remove("d")
		delete(sv.facts, "d")
		h.c.view = &knownView{scriptView: sv, absent: []KnownAbsentNode{{ID: "d", Name: "d"}}}
		h.viewChanged()
		h.scripted("s", pinnedScript)
		w := h.request("s")
		notNowWaits(t, h, w, notNowAbsent)
		h.advance(grace(h))
		e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if !strings.Contains(e.Message, "named by the script is absent") {
			t.Fatalf("%s", e.Message)
		}
	})
}

// Paused and excluded do not pass by themselves: refused at once, each
// with its reason, never "no node".
func TestScriptNotNow_PausedAndExcludedRefused(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.view.modify("d", func(n *core.Node) { n.Paused = true })
		h.viewChanged()
		h.scripted("s", pinnedScript)
		w := h.request("s")
		e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if !strings.Contains(e.Message, "node d, which takes no new load: paused by an operator") || e.RetryAfter == 0 {
			t.Fatalf("%s (retry %v)", e.Message, e.RetryAfter)
		}
	})
	t.Run("excluded", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.cfg.ExcludeNodes = []string{"d"}
		h.viewChanged()
		h.scripted("s", pinnedScript)
		w := h.request("s")
		e := h.failed(w, http.StatusServiceUnavailable, ReasonNodeExcluded)
		if !strings.Contains(e.Message, `excluded by config (exclude_nodes entry "d")`) || e.RetryAfter != 0 {
			t.Fatalf("%s (retry %v)", e.Message, e.RetryAfter)
		}
	})
}

// A machine of the previous run that an operator paused, or that config
// excludes, is refused with that reason, not waited for.
func TestScriptNotNow_KnownAbsentPausedOrExcluded(t *testing.T) {
	for _, c := range []struct {
		name   string
		paused bool
		reason Reason
		text   string
	}{
		{"paused", true, ReasonForcedUnavailable, "paused by an operator"},
		{"excluded", false, ReasonNodeExcluded, "excluded by config"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, sv := scriptHarness(t)
			h.view.remove("d")
			delete(sv.facts, "d")
			h.c.view = &knownView{scriptView: sv, absent: []KnownAbsentNode{{ID: "d", Name: "d", Paused: c.paused}}}
			if !c.paused {
				h.cfg.ExcludeNodes = []string{"d"}
			}
			h.viewChanged()
			h.scripted("s", pinnedScript)
			w := h.request("s")
			if e := h.failed(w, http.StatusServiceUnavailable, c.reason); !strings.Contains(e.Message, c.text) {
				t.Fatalf("%s", e.Message)
			}
		})
	}
}

// A name no node has, now or in the previous run, is still "no node".
func TestScriptNotNow_UnknownNameRefused(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", strings.Replace(pinnedScript, `fleet.node("d")`, `fleet.node("zz")`, 1))
	w := h.request("s")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonScriptRefused)
	if !strings.Contains(e.Message, `fleet.node: no node "zz"`) {
		t.Fatalf("%s", e.Message)
	}
}

// A free node's facts are unchanged: scriptHostNodes adds nothing when
// every node takes new load.
func TestScriptNotNow_FreeNodesUnchanged(t *testing.T) {
	h, _ := scriptHarness(t)
	h.viewChanged()
	got, want := h.c.scriptHostNodes(), h.c.scriptNodes()
	if len(got) != 2 || len(got) != len(want) {
		t.Fatalf("%d facts, want %d", len(got), len(want))
	}
	for _, f := range got {
		if f.NotNow != "" {
			t.Fatalf("%+v", f)
		}
	}
}

// POST /api/plan says what the queue would say for a request arriving now:
// queue for a passing state, reject with the reason for a lasting one; and
// queue, not "the script failed (not_now)", when the node came back while
// the script ran.
func TestScriptNotNow_PlanReport(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", pinnedScript)
	p := h.cfg.Profiles["s"]
	run := func() PlanReport {
		_, err := script.Run(t.Context(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptHostNodes(), shared: testScriptHost}, script.Limits{})
		return h.c.scriptDryPlan(p, nil, err, 0)
	}
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	if r := run(); r.Action != PlanQueue || !strings.Contains(r.Reason, "takes no new load now: offline") {
		t.Fatalf("offline: %s %q", r.Action, r.Reason)
	}
	h.view.modify("d", func(n *core.Node) { n.Online, n.Paused = true, true })
	h.viewChanged()
	if r := run(); r.Action != PlanReject || !strings.Contains(r.Reason, "paused by an operator") {
		t.Fatalf("paused: %s %q", r.Action, r.Reason)
	}
	// the script ran with d offline; d is back when the plan is judged
	h.view.modify("d", func(n *core.Node) { n.Online, n.Paused = false, false })
	h.viewChanged()
	_, err := script.Run(t.Context(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptHostNodes(), shared: testScriptHost}, script.Limits{})
	h.view.modify("d", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	if r := h.c.scriptDryPlan(p, nil, err, 0); r.Action != PlanQueue || strings.Contains(r.Reason, "script failed") {
		t.Fatalf("back during the run: %s %q", r.Action, r.Reason)
	}
	// a node that left: queue within the grace, the absent refusal after
	_, err = script.Run(t.Context(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptHostNodes(), shared: testScriptHost}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	h.view.remove("d")
	h.viewChanged()
	_, err = script.Run(t.Context(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptHostNodes(), shared: testScriptHost}, script.Limits{})
	if r := h.c.scriptDryPlan(p, nil, err, 0); r.Action != PlanQueue || !strings.Contains(r.Reason, "absent") {
		t.Fatalf("left: %s %q", r.Action, r.Reason)
	}
	h.advance(h.cfg.Defaults.ForcedNodeGrace)
	if r := h.c.scriptDryPlan(p, nil, err, 0); r.Action != PlanReject || !strings.Contains(r.Reason, "named by the script is absent") {
		t.Fatalf("left past the grace: %s %q", r.Action, r.Reason)
	}
}

// registeringView registers d (its agent comes back, under the pool lock)
// at the moment the known machines are read: the old order (nodes first,
// known machines later in the step) then sees d in neither list.
type registeringView struct {
	*knownView
	register func()
}

func (v *registeringView) KnownAbsent() []KnownAbsentNode {
	if f := v.register; f != nil {
		v.register = nil
		f()
	}
	return v.knownView.KnownAbsent()
}

// A known machine that registers between the step's two reads is in both
// lists (the view wins), never in neither: the request is not refused "no
// node" and the load starts.
func TestScriptNotNow_RegisterBetweenTheReads(t *testing.T) {
	h, sv := scriptHarness(t)
	d, _ := h.view.get("d")
	df := sv.facts["d"]
	h.view.remove("d")
	delete(sv.facts, "d")
	kv := &knownView{scriptView: sv, absent: []KnownAbsentNode{{ID: "d", Name: "d"}}}
	rv := &registeringView{knownView: kv}
	h.c.view = rv
	h.viewChanged()
	h.scripted("s", pinnedScript)
	rv.register = func() {
		kv.absent = nil
		sv.facts["d"] = df
		h.view.mu.Lock()
		h.view.nodes["d"] = d
		h.view.mu.Unlock()
	}
	w := h.request("s")
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
}

// A not-now wait re-runs its script once per scriptReplan, not twice.
func TestScriptNotNow_OneRunPerReplan(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", pinnedScript)
	h.c.ns("d").agentHold = h.clk.Now().Add(time.Hour)
	w := h.request("s")
	notNowWaits(t, h, w, "held after")
	for i := 0; i < 3; i++ {
		before := h.scriptRuns
		h.advance(scriptReplan + time.Second)
		if got := h.scriptRuns - before; got != 1 {
			t.Fatalf("tick %d: %d script runs, want 1", i, got)
		}
		notNowWaits(t, h, w, "held after")
	}
}

// An unplaced node's detail message (for agent_unreachable: the agent's
// address and firewall advice, with a dial error that changes every
// attempt) stays out of the client's answer and out of the state that
// decides "changed": the reason alone is shown, and a new message alone
// does not re-run the script.
func TestScriptNotNow_UnplacedDetailNotShown(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", pinnedScript)
	h.view.setUnplaced("d", UnplacedAgentUnreachable)
	h.view.setUnplacedMsg("d", "Potluck cannot reach the agent of d at 192.0.2.3:7070 (dial tcp: i/o timeout 1). The usual cause is a firewall")
	h.viewChanged()
	w := h.request("s")
	notNowWaits(t, h, w, "unplaced: "+UnplacedAgentUnreachable)
	before := h.scriptRuns
	for i := 2; i < 5; i++ {
		h.view.setUnplacedMsg("d", fmt.Sprintf("Potluck cannot reach the agent of d at 192.0.2.3:7070 (dial tcp: i/o timeout %d). The usual cause is a firewall", i))
		h.viewChanged()
	}
	if got := h.scriptRuns - before; got != 0 {
		t.Fatalf("%d script runs for a new detail message alone", got)
	}
	h.advance(h.cfg.Defaults.QueueTimeout + time.Second)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if strings.Contains(e.Message, "192.0.2") || strings.Contains(e.Message, "firewall") || !strings.Contains(e.Message, "unplaced: "+UnplacedAgentUnreachable) {
		t.Fatalf("%s", e.Message)
	}
}

// The re-run of a not-now wait is a deadline of its own: with d offline
// (no deadline of its own before the grace) the next tick is the result's
// time plus scriptReplan, and driving only those ticks re-runs the script
// once each.
func TestScriptNotNow_ReplanIsADeadline(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", pinnedScript)
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	w := h.request("s")
	notNowWaits(t, h, w, "offline")
	for i := 0; i < 3; i++ {
		r := h.entry("s").script
		dl, ok := h.c.nextDeadline()
		if !ok || !dl.Equal(r.at.Add(scriptReplan)) {
			t.Fatalf("tick %d: next deadline %v (%v), want the re-run at %v", i, dl, ok, r.at.Add(scriptReplan))
		}
		before := h.scriptRuns
		h.clk.Set(dl)
		h.step(evTick{})
		if h.scriptRuns-before != 1 {
			t.Fatalf("tick %d: %d runs", i, h.scriptRuns-before)
		}
		notNowWaits(t, h, w, "offline")
	}
}

// A pause refuses only the requests that arrive while the node is paused,
// as a kind llama forced node (forcedPausedErr at arrival): a request that
// was already waiting keeps waiting and is served after the unpause.
func TestScriptNotNow_PauseKeepsWaitingRequests(t *testing.T) {
	pause := func(h *harness, on bool) {
		h.view.modify("d", func(n *core.Node) { n.Paused = on })
		h.viewChanged()
	}
	t.Run("waiting on an offline node, then paused", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.view.modify("d", func(n *core.Node) { n.Online = false })
		h.viewChanged()
		w := h.request("s")
		notNowWaits(t, h, w, "offline")
		h.view.modify("d", func(n *core.Node) { n.Online = true })
		pause(h, true)
		h.advance(scriptReplan + time.Second)
		notNowWaits(t, h, w, notNowPaused)
		// a request that arrives now is refused, as at arrival for kind llama
		w2 := h.request("s")
		if e := h.failed(w2, http.StatusServiceUnavailable, ReasonForcedUnavailable); !strings.Contains(e.Message, notNowPaused) {
			t.Fatalf("%s", e.Message)
		}
		h.pending(w)
		pause(h, false)
		if !launchedOn(h, "d") {
			t.Fatalf("no launch on d after the unpause\ntrace:\n%s", strings.Join(h.trace, "\n"))
		}
		h.pending(w) // loading
	})
	t.Run("waiting on a busy plan, then paused", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.llama("big", 2000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
		h.release(h.llamaUp("big", "d"))
		h.scripted("s", pinnedScript)
		w := h.request("s")
		h.pending(w) // held by big, which cannot be evicted yet
		pause(h, true)
		h.advance(scriptReplan + time.Second)
		h.pending(w)
		w2 := h.request("s")
		h.failed(w2, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		h.advance(scriptReplan + time.Second)
		h.pending(w)
	})
}

// A pause does not stop the grace of an offline node: as kind llama, whose
// failFastForced ignores a pause and whose pause refuses at arrival only
// (request.go:81, :88). (a) offline, a request waits, then paused: 503
// offline at the grace, with a forced kind llama profile on the same node
// answered at the same moment. (b) the mirror: paused while a request
// waits, then offline: 503 offline at the grace from the offline. (c) a new
// request for a node both paused and offline: refused "paused" at once, as
// a kind llama request (forcedPausedErr comes before failFastForced).
func TestScriptNotNow_PausedAndOffline(t *testing.T) {
	grace := func(h *harness) time.Duration { return h.cfg.Defaults.ForcedNodeGrace }
	set := func(h *harness, f func(n *core.Node)) { h.view.modify("d", f); h.viewChanged() }
	offlineErr := func(t *testing.T, h *harness, w *waiter) {
		t.Helper()
		e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if !strings.Contains(e.Message, "named by the script is offline") {
			t.Fatalf("%s", e.Message)
		}
	}
	t.Run("offline, waiting, then paused", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.llama("forced", 1000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
		set(h, func(n *core.Node) { n.Online = false })
		w, wf := h.request("s"), h.request("forced")
		notNowWaits(t, h, w, "offline")
		h.advance(10 * time.Second)
		set(h, func(n *core.Node) { n.Paused = true })
		h.advance(grace(h) - 10*time.Second - time.Second)
		h.pending(w)
		h.pending(wf)
		h.advance(time.Second)
		offlineErr(t, h, w)
		h.failed(wf, http.StatusServiceUnavailable, ReasonForcedUnavailable)
	})
	t.Run("paused while waiting, then offline", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.llama("forced", 1000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
		h.c.ns("d").agentHold = h.clk.Now().Add(time.Hour)
		w, wf := h.request("s"), h.request("forced")
		notNowWaits(t, h, w, "held after")
		set(h, func(n *core.Node) { n.Paused = true })
		h.advance(scriptReplan + time.Second)
		h.pending(w)
		h.pending(wf)
		set(h, func(n *core.Node) { n.Online = false })
		h.advance(grace(h) - time.Second)
		h.pending(w)
		h.pending(wf)
		h.advance(time.Second)
		offlineErr(t, h, w)
		h.failed(wf, http.StatusServiceUnavailable, ReasonForcedUnavailable)
	})
	t.Run("a new request for a paused, offline node", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", pinnedScript)
		h.llama("forced", 1000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
		set(h, func(n *core.Node) { n.Online, n.Paused = false, true })
		w, wf := h.request("s"), h.request("forced")
		if e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable); !strings.Contains(e.Message, notNowPaused) {
			t.Fatalf("script: %s", e.Message)
		}
		if e := h.failed(wf, http.StatusServiceUnavailable, ReasonForcedUnavailable); !strings.Contains(e.Message, "paused") {
			t.Fatalf("kind llama: %s", e.Message)
		}
	})
}

// A reinstalled machine: a new node under the old name while the old
// entry is still listed offline. While the new one is briefly held, the
// name resolves to it (online and in the view wins among nodes that take
// no new load) and the request waits; then the load starts on it. Two
// same-named nodes that are both there and both not usable now make the
// request wait too, never "ambiguous".
func TestScriptNotNow_ReinstalledSameName(t *testing.T) {
	desk := strings.Replace(pinnedScript, `fleet.node("d")`, `fleet.node("desk")`, 1)
	setup := func(t *testing.T) (*harness, *scriptView) {
		h, sv := scriptHarness(t)
		h.view.modify("d", func(n *core.Node) { n.Hostname = "desk" })
		f := sv.facts["d"]
		f.Name = "desk"
		sv.facts["d"] = f
		old := laptop("old", 7000)
		old.Hostname, old.Online, old.Addr = "desk", false, "192.0.2.9:50052"
		h.view.set(old)
		h.viewChanged()
		h.scripted("s", desk)
		return h, sv
	}
	t.Run("the new one is held, the old one offline", func(t *testing.T) {
		h, _ := setup(t)
		h.c.ns("d").agentHold = h.clk.Now().Add(pausedRefusalHold)
		w := h.request("s")
		notNowWaits(t, h, w, "held after")
		h.advance(pausedRefusalHold + scriptReplan)
		if !launchedOn(h, "d") {
			t.Fatalf("no launch on d\ntrace:\n%s", strings.Join(h.trace, "\n"))
		}
	})
	t.Run("both there, both held", func(t *testing.T) {
		h, sv := setup(t)
		h.view.modify("old", func(n *core.Node) { n.Online = true })
		sv.facts["old"] = EngineNodeFacts{Name: "desk", Platform: "linux-x86_64", Capabilities: sv.facts["d"].Capabilities, MemAvailableMiB: 6000}
		h.viewChanged()
		h.c.ns("d").agentHold = h.clk.Now().Add(time.Hour)
		h.c.ns("old").agentHold = h.clk.Now().Add(time.Hour)
		w := h.request("s")
		h.pending(w)
		if e := h.entry("s").script; e == nil || e.notNowWhy == "" {
			t.Fatalf("not a not-now wait: %+v", e)
		}
	})
}

// A plan whose ready timeout passes a day gets one WARN per value (a typo
// such as a tiny link speed in the formula); the plan is used as returned,
// as Go's load timeout has no ceiling either.
func TestScript_LongReadyTimeoutWarns(t *testing.T) {
	h, _ := scriptHarness(t)
	long := strings.Replace(pinnedScript, "ready_timeout_s = 120", "ready_timeout_s = 90000", 1)
	if long == pinnedScript {
		t.Fatal("pinnedScript changed")
	}
	h.scripted("s", long)
	h.request("s")
	h.advance(scriptReplan)
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
	recs := h.logs.find("script plan ready timeout is over a day", "profile", "s", "ready_timeout_s", 90000)
	if len(recs) != 1 || recs[0].Level != slog.LevelWarn {
		t.Fatalf("want one WARN, got %+v", recs)
	}
	h2, _ := scriptHarness(t)
	h2.scripted("s", strings.Replace(pinnedScript, "ready_timeout_s = 120", "ready_timeout_s = 86400", 1))
	h2.request("s")
	h2.advance(scriptReplan)
	if recs := h2.logs.find("script plan ready timeout is over a day"); len(recs) != 0 {
		t.Fatalf("a day exactly warned: %+v", recs)
	}
}
