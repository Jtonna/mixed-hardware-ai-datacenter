package scheduler

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// Tests that stay on built-in profiles because their rule cannot be said on
// a script profile (each says why). This whole file goes with the built-in
// planner; nothing outside it uses it.

// ---- from rules_exclude_test.go ----

// Left: fleet.place's refusal does not name the excluded nodes (the waiting: TestExclude_OnlyFittingNodeExcluded_RequestWaits).
func TestExclude_OnlyFittingNodeExcluded_RequestWaitsWithReason(t *testing.T) {
	// Only a has room (b is nearly full). a is excluded, so m waits; it never lands on a.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 3000))
	h.cfg.ExcludeNodes = []string{"a"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000)
	h.step(evTick{})
	r := h.c.dryPlan("m")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "1 node excluded by config: a") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	h.pending(w)
	h.wantState("m", "absent")
	if got := h.waitReasonOf("m"); !strings.Contains(got, "1 node excluded by config: a") {
		t.Fatalf("status wait reason = %q", got)
	}
	h.advance(5 * time.Minute)
	// 0.1.7 review, ES3: an automatic profile is not refused for the
	// exclusion (only a profile that forces an excluded node is): it keeps
	// the ordinary refusal of a request that found no room, and the message
	// says how many nodes are excluded.
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if e.RetryAfter == 0 || !strings.Contains(e.Message, "1 node excluded by config: a") || strings.Count(e.Message, "excluded by config") != 1 {
		t.Fatalf("error = %+v", e)
	}
	if len(h.prober.calls) != 0 {
		t.Fatalf("pre-flight ran: %v", h.prober.calls)
	}
}

// Left: a script's refusal has a Retry-After and no figures of its own (the capacity rule: TestExclude_CapacityLeavesTheExcludedNodeOut).
func TestExclude_CapacityCheckIgnoresExcludedNode(t *testing.T) {
	// a+b together could hold 20000 (15000 each by plan budget); without a they cannot.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 20000)
	if err := h.c.capacity(h.c.cfg.Profiles["m"]); err != nil {
		t.Fatalf("fixture: both nodes should hold it: %v", err)
	}
	h.cfg.ExcludeNodes = []string{"a"}
	w := h.request("m")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.RetryAfter != 0 || e.CapacityMiB != 15000 {
		t.Fatalf("error = %+v, want permanent with capacity 15000", e)
	}
}

// Left: a script profile's plan report does not fill ExcludedBy (all else: TestExclude_RefusalNamesTheEntryAlsoForAnAbsentNode).
//
// 0.1.7: the refusal names the exclude_nodes entry, and a forced node that
// exclude_nodes names is refused even while it is not in the view (an
// excluded agent that is away): only a configuration change fixes it.
func TestExclude_RefusalNamesTheEntryAndCoversAnAbsentNode(t *testing.T) {
	a := ps5("02:00:00:00:00:01", 2, 15000)
	a.Hostname = "ps5-test7"
	h := newHarness(t).nodes(a, ps5("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"ps5-test*", "02:00:00:00:00:31"}
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"02:00:00:00:00:01"} })
	h.llama("g", 8000, func(p *core.Profile) { p.ForceNodes = []string{"02:00:00:00:00:31"} }) // not in the view
	h.step(evTick{})
	for name, entry := range map[string]string{"f": "ps5-test*", "g": "02:00:00:00:00:31"} {
		r := h.c.dryPlan(name)
		if r.Action != PlanReject || !strings.Contains(r.Reason, `exclude_nodes entry "`+entry+`"`) || !strings.Contains(r.Reason, "is excluded by config") ||
			r.ExcludedBy != entry {
			t.Fatalf("%s: plan = %+v", name, r)
		}
		e := h.failed(h.request(name), http.StatusServiceUnavailable, ReasonNodeExcluded)
		if e.RetryAfter != 0 || e.Message != r.Reason {
			t.Fatalf("%s: error = %+v", name, e)
		}
	}
	// Lifting the exclusion makes f work again, untouched.
	nc := cloneCfg(h.cfg)
	nc.ExcludeNodes = nil
	h.step(evConfig{cfg: nc})
	if r := h.c.dryPlan("f"); r.Action != PlanStart {
		t.Fatalf("after lifting: %+v", r)
	}
	h.ready("f")
	h.wantNodes("f", "02:00:00:00:00:01")
}

// Left: the words of the refusal, its reason and its missing Retry-After are the built-in path's (refused at once: TestExclude_TiersOfOnlyExcludedNodes_RefusedAtOnce).
//
// 0.1.7 review, N2-2: an automatic profile whose allow_tiers only excluded
// nodes satisfy can never be placed while the exclusion holds. It is refused
// at once (not after queue_timeout, and not as "cluster busy": nothing is
// busy), with the ordinary reason "does not fit" (a judged refusal, not
// "node excluded", which is kept for profiles that force an excluded node),
// and the message names the exclusion.
func TestExclude_AllowTiersOnlyExcludedNodes_RefusedAtOnce(t *testing.T) {
	b := ps5("b", 4, 15000)
	b.Priority = 2
	h := newHarness(t).nodes(ps5("a", 2, 15000), b)
	h.cfg.ExcludeNodes = []string{"a"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000, func(p *core.Profile) { p.AllowTiers = []int{1} })
	h.step(evTick{})
	if r := h.c.dryPlan("m"); r.Action != PlanReject || r.ExcludedBy != "" || !strings.Contains(r.Reason, "excluded by config") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.RetryAfter != 0 || !strings.Contains(e.Message, "allow_tiers [1] admits only nodes excluded by config: a") {
		t.Fatalf("error = %+v", e)
	}
	if strings.Count(e.Message, "excluded by config") != 1 {
		t.Fatalf("the exclusion is said more than once: %q", e.Message)
	}
}

// ---- from rules_failure_test.go ----

// Left: only a pre-flight resets the quarantine level, and scripts have none (the doubling: TestQuarantine_DoublesPerRepeat).
func TestQuarantine_DoublesPerRepeatAndResetsOnSuccess(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.prober.fail["192.0.2.2:50052"] = probeFail("192.0.2.2:50052")
	w := h.request("m")
	want := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
	for i, d := range want {
		ns := h.c.nodes["a"]
		if got := ns.quarUntil.Sub(h.clk.Now()); got != d {
			t.Fatalf("quarantine %d = %v, want %v", i, got, d)
		}
		h.advance(d) // expires; the entry is placed and probed again
	}
	delete(h.prober.fail, "192.0.2.2:50052")
	h.advance(240 * time.Second)
	h.wantState("m", "starting")
	if ns := h.c.nodes["a"]; ns.quarLevel != 0 || h.c.quarantined("a") {
		t.Fatalf("quarantine not reset: %+v", ns)
	}
	_ = w
}

// Left: a script states its need; there is no need provider to fail.
func TestFailure_NeedProviderError_IsLoadFailureNotCrash(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 0)
	h.needErr["m"] = errors.New("model file: open /models/m.gguf: no such file")
	w := h.request("m")
	h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
	w2 := h.request("m")
	h.failed(w2, http.StatusServiceUnavailable, ReasonBackoff)
}

// Left: with agents a lost node counts at once, not after 30 s (TestFailure_NodeLoss_KillsInstance).
func TestFailure_NodeLoss_After30sKillsInstance(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.autoExit = false
	g := h.ready("m")
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(29 * time.Second)
	h.wantState("m", "ready")
	h.advance(time.Second)
	h.wantState("m", "stopping")
	if modes := h.child("m").stopModes(); len(modes) != 1 || modes[0] != instance.StopKill {
		t.Fatalf("stop modes %v, want SIGKILL", modes)
	}
	_ = g
}

// Left: with agents there is no 30 s count to reset.
func TestFailure_NodeLoss_CounterResetsOnReconnect(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.ready("m")
	h.view.remove("a")
	h.viewChanged()
	h.advance(20 * time.Second)
	h.view.reconnect()
	h.viewChanged()
	h.advance(20 * time.Second)
	h.wantState("m", "ready")
	h.view.set(ps5("a", 2, 7000))
	h.viewChanged()
	h.advance(time.Minute)
	h.wantState("m", "ready")
}

// ---- from rules_noauto_test.go ----

// Left: fleet.place's refusal does not name the no_auto nodes left out (the placement rule: TestNoAuto_AutoPlacementNeverOnTheOnlyNodeWithRoom).
func TestNoAuto_AutoPlacementSkipsTheOnlyNodeWithRoom(t *testing.T) {
	// Only a has room now (b is nearly full); a is no_auto, so the automatic
	// request waits and never lands there. The wait reason names no_auto_nodes.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 3000))
	h.cfg.NoAutoNodes = []string{"A"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000)
	h.step(evTick{})
	if r := h.c.dryPlan("m"); r.Action != PlanQueue || !strings.Contains(r.Reason, "node a is in no_auto_nodes") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	h.pending(w)
	h.wantState("m", "absent")
	h.advance(5 * time.Minute)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if !strings.Contains(e.Message, "no_auto_nodes") {
		t.Fatalf("error = %+v", e)
	}
	if ns := h.c.nodes["a"]; ns != nil && (ns.holder != "" || ns.claim != "") {
		t.Fatalf("no_auto node held or claimed: %+v", ns)
	}
	if len(h.prober.calls) != 0 {
		t.Fatalf("pre-flight ran: %v", h.prober.calls)
	}
}

// Left: as above, and the reason is script refused (the capacity rule: TestNoAuto_CapacityLeavesTheNodeOut).
func TestNoAuto_CapacityCheckIgnoresTheNode(t *testing.T) {
	// a+b together could hold 20000; without a they cannot, so the automatic
	// request fails at once and the message names the no_auto node.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.NoAutoNodes = []string{"a"}
	h.llama("m", 20000)
	w := h.request("m")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.CapacityMiB != 15000 || !strings.Contains(e.Message, "no_auto_nodes") {
		t.Fatalf("error = %+v", e)
	}
}

// ---- from rules_queue_test.go ----

// Left: a script that names a node nobody has is refused at once (TestScriptNotNow_UnknownNameRefused), and one that names a lost node after forced_node_grace; no wait for a missing node ends at queue_timeout.
func TestRule_QueueTimeout_503ForcedUnavailable(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"a", "ghost"} })
	w := h.request("f")
	h.advance(600 * time.Second)
	h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
}

// Left: queue_timeout answers a script profile cluster busy, also while the view is stale (TestRule_QueueTimeout_WhileTheViewIsStale).
func TestRule_QueueTimeout_503FleetStale(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.view.stale()
	h.advance(61 * time.Second)
	w := h.request("m")
	h.advance(600 * time.Second)
	h.failed(w, http.StatusServiceUnavailable, ReasonFleetStale)
}

// Left: a script's waiting request is not kept: once the figure without our instance is recorded lower, it is refused as never fitting (the claim and the figure: TestStep4_NoRoomOnTheClaim_DropsItAndRecordsEmpty).
func TestStep4_RefitFails_DropsClaimAndRecordsEmpty(t *testing.T) {
	h := twoBigBuiltin(t)
	h.autoExit = false
	g := h.ready("big")
	h.release(g)
	w := h.request("other")
	h.advance(30 * time.Second)
	h.wantClaim("other", "a")
	// Something else takes memory on a while big stops.
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 9000 })
	h.exitChild(h.inst("big").iid, instanceExit(0))
	h.step(evTick{})
	h.advance(3 * time.Second) // settle + fetch: a has 9000 free, budget 8000 < 12000
	// just released: the claim waits for figures after the window (AS1)
	h.wantClaim("other", "a")
	h.advance(30 * time.Second)
	h.viewChanged()
	h.noClaim("other")
	ns := h.c.nodes["a"]
	if !ns.hasClaim || ns.emptyClaim != 9000 {
		t.Fatalf("empty figure not recorded: %+v", ns)
	}
	if got := h.c.planBudget("a", h.viewNode("a")); got != 8000 {
		t.Fatalf("plan budget = %d, want 9000-1000", got)
	}
	h.pending(w)
	h.wantState("other", "absent")
}

// ---- from scenarios_test.go ----

// Left: with agents a node missing from the view ends its instances at once; the 30 s are the fleet feed's.
func TestScenario_FeedReconnectsWithEmptyView_WhileLoadedAndQueued(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("big", 12000)
	h.llama("m", 8000)
	h.llama("pair", 25000)
	gb := h.ready("big")
	gm := h.ready("m")
	wp := h.request("pair")
	h.advance(61 * time.Second)
	h.wantClaim("pair", "a", "b")
	// The fleet console restarts: the stream reconnects with nobody in it.
	saved := h.view.Nodes()
	for _, n := range saved {
		h.view.remove(n.ID)
	}
	h.view.reconnect()
	h.viewChanged()
	h.noClaim("pair") // claimed nodes are not in the view: not eligible
	h.wantState("big", "ready")
	h.wantState("m", "ready")
	h.granted(h.request("big")) // loaded instances keep serving
	h.advance(20 * time.Second)
	h.view.set(saved...) // nodes report again within 30 s
	h.viewChanged()
	h.advance(time.Minute)
	h.wantState("big", "draining")
	h.wantState("m", "draining")
	h.pending(wp)
	_, _ = gb, gm
}

// Left: as above.
func TestScenario_FeedReconnectsEmpty_NodesNeverReturn_InstancesKilled(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.ready("m")
	h.view.remove("a")
	h.view.reconnect()
	h.viewChanged()
	h.advance(29 * time.Second)
	h.wantState("m", "ready")
	h.advance(time.Second)
	h.wantState("m", "absent")
}

// Left: a script never places over the scheduler's own machine and a node together.
func TestScenario_CommandProfileOnLocalEvictsIdleLLMIncludingLocal(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 9000), hostNode(8000))
	h.llama("llm", 13000) // a pool of the PS5 and the host machine
	h.command("whisper", 5400)
	h.release(h.ready("llm"))
	h.wantNodes("llm", "a", "host-1")
	ww := h.request("whisper")
	h.advance(30 * time.Second) // hold passes; llm is idle: stopped
	h.wantState("llm", "absent")
	h.wantClaim("whisper", "host-1")
	h.advance(2 * time.Second) // the host machine settles (2 s)
	h.wantState("whisper", "starting")
	h.wantNodes("whisper", "host-1")
	h.healthy("whisper")
	h.granted(ww)
	// The PS5 was released but not claimed.
	if ns := h.c.nodes["a"]; ns.claim != "" || ns.holder != "" {
		t.Fatalf("a: %+v", ns)
	}
}

// twoBigBuiltin is twoBig on built-in profiles.
func twoBigBuiltin(t *testing.T) *harness {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("big", 12000)
	h.llama("other", 12000)
	return h
}
