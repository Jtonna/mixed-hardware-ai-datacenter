package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// exclude_nodes (design 6): an excluded node is never used, never counted,
// never pre-flighted; it still shows in the status view.

func (h *harness) nodeStatus(id core.NodeID) NodeStatus {
	h.t.Helper()
	for _, n := range h.c.statusDoc().View.Nodes {
		if n.ID == id {
			return n
		}
	}
	h.t.Fatalf("node %s not in status view", id)
	return NodeStatus{}
}

func TestExclude_AutoPlacementSkipsExcludedNode(t *testing.T) {
	// a is the tightest fit (the placer's pick), but excluded: the model lands on b.
	h := fleetHarness(t).nodes(smallNode("a", 2, 8500), smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"A"} // id, case-insensitive
	h.placed("m", 6000)
	h.ready("m")
	h.wantNodes("m", "b")
	if launchedOn(h, "a") {
		t.Fatalf("launched on the excluded node: %v", h.generics)
	}
}

func TestExclude_ByHostnameGlob(t *testing.T) {
	a := smallNode("02:00:00:00:00:01", 2, 15000)
	a.Hostname = "pod-test7"
	a.FreeMiB = 8500
	h := fleetHarness(t).nodes(a, smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"POD-TEST*"}
	h.placed("m", 6000)
	h.ready("m")
	h.wantNodes("m", "b")
}

func TestExclude_OnlyFittingNodeExcluded_RequestWaits(t *testing.T) {
	// Only a has room (b is nearly full). a is excluded, so m waits; it never lands on a.
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 3000))
	h.cfg.ExcludeNodes = []string{"a"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.placed("m", 8000)
	h.step(evTick{})
	if r := h.plan("m"); r.Action != PlanQueue {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	h.pending(w)
	h.wantState("m", "absent")
	h.advance(5 * time.Minute)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if e.RetryAfter == 0 {
		t.Fatalf("error = %+v", e)
	}
	if len(h.generics) != 0 || len(h.wlaunches) != 0 {
		t.Fatalf("launched: %v %v", h.generics, h.wlaunches)
	}
}

func TestExclude_CapacityLeavesTheExcludedNodeOut(t *testing.T) {
	// a+b together could hold 20000 (15000 each by plan budget); without a they cannot.
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("m", 20000)
	h.step(evTick{})
	if r := h.placeNow("m"); !r.OK {
		t.Fatalf("fixture: both nodes should hold it: %+v", r)
	}
	h.cfg.ExcludeNodes = []string{"a"}
	w := h.request("m")
	h.neverHeld(w, 20000, 15000)
}

func TestExclude_PlanDoesNotEvictOntoExcludedNode(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"a"}
	h.placed("one", 12000)
	h.placed("two", 12000)
	h.ready("one")
	h.wantNodes("one", "b")
	w := h.request("two") // only b could hold it, and one is on b; a is not an option
	h.pending(w)
	h.wantState("two", "absent")
	if ns := h.c.nodes["a"]; ns != nil && (ns.holder != "" || ns.claim != "") {
		t.Fatalf("excluded node held or claimed: %+v", ns)
	}
}

func TestExclude_LocalNodeNeverUsed(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(7000), smallNode("a", 2, 15000))
	h.cfg.ExcludeNodes = []string{"host-1"}
	h.placed("m", 6000)
	h.ready("m")
	h.wantNodes("m", "a")
	h.command("whisper", 1000)
	w := h.request("whisper") // command profiles run on the local node only
	e := h.failed(w, http.StatusServiceUnavailable, ReasonNodeExcluded)
	if e.RetryAfter != 0 || !strings.Contains(e.Message, "excluded by config") || !strings.Contains(e.Message, "host-1") ||
		!strings.Contains(e.Message, "exclude_nodes") {
		t.Fatalf("error = %+v", e)
	}
}

func TestExclude_ForcedProfileNamingExcludedNodeFailsPermanently(t *testing.T) {
	// The exclusion is a glob on the hostname; the profile names the node by id,
	// so config load could not tell. The request fails with no Retry-After.
	a := smallNode("02:00:00:00:00:01", 2, 15000)
	a.Hostname = "pod-test7"
	h := fleetHarness(t).nodes(a, smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"pod-test*"}
	h.placed("f", 8000, onNodes("02:00:00:00:00:01", "b"))
	h.step(evTick{})
	r := h.plan("f")
	if r.Action != PlanReject || !strings.Contains(r.Reason, "named node pod-test7") || !strings.Contains(r.Reason, "excluded by config") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("f")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonNodeExcluded)
	if e.RetryAfter != 0 || !strings.Contains(e.Message, "profile f") || !strings.Contains(e.Message, "named node pod-test7") || !strings.Contains(e.Message, "excluded by config") {
		t.Fatalf("error = %+v", e)
	}
	h.wantState("f", "absent")
	h.noEntry("f")
	if len(h.generics) != 0 || len(h.wlaunches) != 0 {
		t.Fatalf("launched: %v %v", h.generics, h.wlaunches)
	}
}

func TestExclude_ForcedNodeExcludedAfterQueueingFailsPermanently(t *testing.T) {
	// The named node (by id) has not registered again since the scheduler
	// started and its name is not known: the request queues, for only its
	// hostname can tie it to the glob. Then it appears and is excluded.
	h := fleetHarness(t).nodes(smallNode("b", 4, 15000))
	h.knownAbsent(KnownAbsentNode{ID: "02:00:00:00:00:09"})
	h.cfg.ExcludeNodes = []string{"pod-new*"}
	h.placed("f", 8000, onNodes("02:00:00:00:00:09"))
	h.viewChanged()
	w := h.request("f")
	h.pending(w)
	n := smallNode("02:00:00:00:00:09", 2, 15000)
	n.Hostname = "pod-new"
	h.view.set(smallNode("b", 4, 15000), n)
	h.knownAbsent()
	h.viewChanged()
	e := h.failed(w, http.StatusServiceUnavailable, ReasonNodeExcluded)
	if e.RetryAfter != 0 {
		t.Fatalf("want permanent, got %+v", e)
	}
	h.noEntry("f")
}

func TestExclude_ForcedNodeAbsentStillQueues(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("b", 4, 15000))
	h.knownAbsent(KnownAbsentNode{ID: "ghost", Name: "ghost"})
	h.cfg.ExcludeNodes = []string{"pod-other"}
	h.placed("f", 8000, onNodes("ghost"))
	h.viewChanged()
	w := h.request("f")
	h.pending(w)
	if h.entry("f") == nil {
		t.Fatal("entry missing")
	}
}

func TestExclude_StatusShowsExcludedNode(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"a"}
	h.step(evTick{})
	a, b := h.nodeStatus("a"), h.nodeStatus("b")
	if !a.Excluded || a.Eligible || a.ExcludedBy != "a" {
		t.Fatalf("a: excluded=%v eligible=%v", a.Excluded, a.Eligible)
	}
	if b.Excluded || !b.Eligible || b.ExcludedBy != "" {
		t.Fatalf("b: excluded=%v eligible=%v", b.Excluded, b.Eligible)
	}
}

func TestExclude_LoggedOnceWhenFirstSeen(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"pod-*"}
	h.step(evTick{})
	h.view.set(smallNode("pod-new", 2, 15000), smallNode("b", 4, 15000))
	h.viewChanged()
	h.viewChanged()
	h.step(evTick{})
	recs := h.logs.find(h.c.say("excluded node in fleet view"), "node", "pod-new")
	if len(recs) != 1 {
		t.Fatalf("logged %d times for pod-new, want 1", len(recs))
	}
	if recs[0].Level.String() != "INFO" || recs[0].Attrs["entry"] != "pod-*" {
		t.Fatalf("record %+v", recs[0])
	}
}

func TestExclude_NoExclusionsNoLog(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.step(evTick{})
	if n := len(h.logs.find(h.c.say("excluded node in fleet view"))); n != 0 {
		t.Fatalf("logged %d times", n)
	}
}

// 0.1.7: the refusal names the exclude_nodes entry, and a forced node that
// exclude_nodes names is refused even while it is not in the view (an
// excluded agent that is away): only a configuration change fixes it.
func TestExclude_RefusalNamesTheEntryAlsoForAnAbsentNode(t *testing.T) {
	a := smallNode("02:00:00:00:00:01", 2, 15000)
	a.Hostname = "pod-test7"
	h := fleetHarness(t).nodes(a, smallNode("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"pod-test*", "02:00:00:00:00:31"}
	h.placed("f", 8000, onNodes("02:00:00:00:00:01"))
	h.placed("g", 8000, onNodes("02:00:00:00:00:31")) // not in the view
	h.knownAbsent(KnownAbsentNode{ID: "02:00:00:00:00:31", Name: "pod-away"})
	h.viewChanged()
	for name, entry := range map[string]string{"f": "pod-test*", "g": "02:00:00:00:00:31"} {
		r := h.plan(name)
		if r.Action != PlanReject || !strings.Contains(r.Reason, `exclude_nodes entry "`+entry+`"`) || !strings.Contains(r.Reason, "excluded by config") {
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
	if r := h.plan("f"); r.Action != PlanStart {
		t.Fatalf("after lifting: %+v", r)
	}
	h.ready("f")
	h.wantNodes("f", "02:00:00:00:00:01")
}

// 0.1.7 review, N2-2: an automatic profile whose allow_tiers only excluded
// nodes satisfy can never be placed while the exclusion holds. It is refused
// at once (not after queue_timeout, and not as "cluster busy": nothing is
// busy), with the ordinary reason "does not fit" (a judged refusal, not
// "node excluded", which is kept for profiles that force an excluded node),
// and the message names the exclusion.
func TestExclude_TiersOfOnlyExcludedNodes_RefusedAtOnce(t *testing.T) {
	b := smallNode("b", 4, 15000)
	b.Priority = 2
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), b)
	h.cfg.ExcludeNodes = []string{"a"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.placed("m", 8000, inTiers(1))
	h.step(evTick{})
	if r := h.plan("m"); r.Action != PlanReject || r.ExcludedBy != "" {
		t.Fatalf("plan = %+v", r)
	}
	h.neverHeld(h.request("m"), 8000, 0)
}
