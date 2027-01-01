package scheduler

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Design 7.1, 7.2, 7.5, 7.6 as they apply to the stateful core.

func TestSettle_NodeUnusableThenFetchedFigures(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.placed("n", 8000, onNodes("a"))
	h.autoFetch = false
	h.release(h.ready("m"))
	h.step(evUnload{profile: "m"})
	if h.c.nodes["a"].settle != setWaiting {
		t.Fatalf("a not settling")
	}
	w := h.request("n")
	h.advance(2 * time.Second)
	h.wantState("n", "absent")
	h.advance(time.Second)
	if h.c.nodes["a"].settle != setFetching || len(h.fetches) != 1 {
		t.Fatalf("no fetch after settle: %v", h.c.nodes["a"].settle)
	}
	h.wantState("n", "absent")
	h.completeFetches()
	h.wantState("n", "starting")
	_ = w
}

func TestSettle_FetchFails_TreatedOffline(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.placed("n", 8000, onNodes("a"))
	h.release(h.ready("m"))
	h.view.fetchErr["a"] = errors.New("console down")
	h.step(evUnload{profile: "m"})
	w := h.request("n")
	h.advance(3 * time.Second)
	if h.c.nodes["a"].settle != setFailed || h.c.eligible("a") {
		t.Fatalf("a after failed fetch: %v eligible=%v", h.c.nodes["a"].settle, h.c.eligible("a"))
	}
	h.wantState("n", "absent")
	delete(h.view.fetchErr, "a")
	h.advance(3 * time.Second) // fetched again
	h.wantState("n", "starting")
	_ = w
}

func TestEmpty_ForgottenOnSuccessfulLoad(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	ns := h.c.ns("a")
	ns.emptyClaim, ns.hasClaim = 9000, true
	h.ready("m")
	if ns.hasClaim {
		t.Fatalf("empty figures kept after a successful load: %+v", ns)
	}
	if got := h.c.planBudget("a", h.viewNode("a")); got != 15000 {
		t.Fatalf("plan budget %d, want total-headroom 15000", got)
	}
}

func TestCapacity_NeverHeld_503AtOnceWithFigures(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), laptop("al", 7000))
	h.placed("huge", 40000)
	h.neverHeld(h.request("huge"), 40000, 15000+7800)
	h.noEntry("huge")
	// a script that names its node: refused by the scheduler, for good
	h.placed("named", 40000, onNodes("a"))
	e := h.failed(h.request("named"), http.StatusServiceUnavailable, ReasonDoesNotFit)
	if !strings.Contains(e.Message, "40000 MiB") || !strings.Contains(e.Message, "15000 MiB") {
		t.Fatalf("message %q", e.Message)
	}
	if e.RetryAfter != 0 {
		t.Fatalf("Retry-After = %v: the error is permanent, retrying cannot help", e.RetryAfter)
	}
	h.noEntry("named")
}

func TestCapacity_CountsQuarantinedAndSettlingNodes(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("pair", 25000)
	h.placed("m", 8000)
	h.autoFetch = false
	h.release(h.ready("m"))
	h.step(evUnload{profile: "m"}) // its node settles
	h.c.quarantine("b", errBoom)
	w := h.request("pair")
	h.pending(w)
	h.entry("pair")
}

func TestCapacity_SkippedWhileStale_TimesOut(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("huge", 40000)
	h.view.stale()
	h.advance(61 * time.Second)
	w := h.request("huge")
	h.pending(w)
	h.advance(600 * time.Second)
	h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
}

func TestEligibility_StaleView_RemoteIneligibleLocalIsFine(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), hostNode(8000))
	h.placed("m", 6000)
	h.command("c", 6000)
	h.view.stale()
	h.advance(61 * time.Second)
	w := h.request("m")
	h.pending(w)
	h.wantState("m", "absent")
	h.request("c")
	h.wantNodes("c", "host-1")
}

func TestEligibility_NoAddressNotUsed(t *testing.T) {
	n := smallNode("a", 2, 15000)
	n.Addr = ""
	h := fleetHarness(t).nodes(n, smallNode("b", 4, 15000))
	h.placed("m", 6000)
	h.request("m")
	h.wantNodes("m", "b")
}

func TestEligibility_AllowTiers(t *testing.T) {
	h := fleetHarness(t).nodes(gpuNode(8000), laptop("al", 7800))
	h.placed("m", 6000, inTiers(3))
	h.request("m")
	h.wantNodes("m", "node-g")
}

func TestNamed_PlacedInTheScriptsOrderWithItsSplit(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), laptop("al", 7800))
	h.placed("bench", 10000, onNodes("al", "a"), splitAs(40, 60))
	h.request("bench")
	h.wantNodes("bench", "al", "a")
	v := h.c.instScriptView(h.inst("bench"))
	if len(v.Roles) != 2 || v.Roles[0].Node != "al" || v.Roles[0].DeviceMiB != 4000 || v.Roles[1].Node != "a" || v.Roles[1].DeviceMiB != 6000 {
		t.Fatalf("roles %+v", v.Roles)
	}
}

func TestLoadTimeout_CommandUsesCommandLoadTimeout(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(8000))
	h.command("whisper", 5000)
	h.request("whisper")
	if got := h.inst("whisper").loadTimeout; got != 900*time.Second {
		t.Fatalf("load timeout %v", got)
	}
	argv := h.child("whisper").Argv()
	if argv[0] != "whisper" || argv[2] != "5801" || h.child("whisper").health != "/ready" {
		t.Fatalf("argv %v health %q", argv, h.child("whisper").health)
	}
}

func TestCommand_LocalNodeOnly(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), hostNode(4000))
	h.command("whisper", 5000)
	w := h.request("whisper") // live budget 3800 on the local node; the small node is never used
	h.pending(w)
	h.wantState("whisper", "absent")
	h.command("flux", 9000)
	w2 := h.request("flux") // capacity: the local node alone, 8000-200 < 9000
	h.failed(w2, http.StatusServiceUnavailable, ReasonDoesNotFit)
}

// Regression (review item 1): the local node keeps one id, so an instance on
// it stays its holder, and stays evictable, when the view's local entry is
// refreshed or replaced; the settle fetch then targets that same id.
func TestLocalNode_HolderAndEvictionSurviveViewRefresh(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(8000))
	h.command("m", 6000)
	g := h.ready("m")
	h.release(g)
	h.wantNodes("m", "host-1")

	// refreshed figures, then replaced (removed and re-added) entry
	h.view.modify("host-1", func(n *core.Node) { n.FreeMiB = 1500; n.Hostname = "host-1" })
	h.viewChanged()
	h.view.remove("host-1")
	h.viewChanged()
	h.view.set(hostNode(7800))
	h.viewChanged()
	if got := h.c.nodes["host-1"].holder; got != "m" {
		t.Fatalf("holder of host-1 = %q, want m", got)
	}
	if len(h.c.nodes) != 1 {
		t.Fatalf("ghost node ids: %v", h.c.nodes)
	}

	h.command("whisper", 5000)
	w := h.request("whisper")
	h.pending(w)
	h.advance(h.cfg.Defaults.MaxHold)
	h.wantState("m", "absent")  // evicted: it was still associated with the node
	h.advance(10 * time.Second) // settle, then the fetch of the same id
	h.wantState("whisper", "starting")
	if len(h.c.nodes) != 1 {
		t.Fatalf("ghost node ids: %v", h.c.nodes)
	}
}
