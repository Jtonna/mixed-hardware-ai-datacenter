package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// failedClaim is a scheduler whose own machine (8000 MiB, 200 kept free) has
// just failed a claim: victim (needs 6000, took 2000) was unloaded for big
// (needs 7000) while another program held 3000, and 5000 is free. big's
// request is still queued.
func failedClaim(t *testing.T) (*harness, *waiter) {
	t.Helper()
	h := fleetHarness(t).nodes(hostNode(8000))
	h.command("victim", 6000)
	h.command("big", 7000)
	h.release(h.ready("victim"))
	h.hostFree(3000)
	h.advance(h.c.cfg.Defaults.MinHold + time.Second)
	w := h.request("big")
	h.hostFree(5000)
	h.wantState("victim", "absent")
	h.advance(releaseWindow(h))
	h.pending(w)
	if ns := h.c.nodes["host-1"]; !ns.hasClaim || ns.emptyClaim != 5000 {
		t.Fatalf("no failed claim at 5000: %+v", ns)
	}
	return h, w
}

func (h *harness) hostFree(mib int) {
	h.t.Helper()
	h.nodes(hostNode(mib))
	h.viewChanged()
}

// releaseWindow is longer than a node's figure may show what just left it.
func releaseWindow(h *harness) time.Duration {
	return max(h.c.cfg.Defaults.FreeAverageWindow, releaseGrace) + time.Second
}

// overCapacity: a request for profile is refused at once.
func (h *harness) overCapacity(profile string) {
	h.t.Helper()
	e := h.failed(h.request(profile), http.StatusServiceUnavailable, ReasonDoesNotFit)
	if !strings.Contains(e.Message, "can hold at most") {
		h.t.Fatalf("%s: %s", profile, e.Message)
	}
}

// Every profile needs more than a failed claim left, so no load can succeed
// and clear that figure: they load again once the memory is free.
func TestEmpty_FreeAgainAfterAFailedClaim(t *testing.T) {
	for _, p := range []string{"victim", "big"} {
		h, w := failedClaim(t)
		h.advance(h.c.cfg.Defaults.QueueTimeout)
		h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
		h.overCapacity("victim") // 6000 of 5000 free
		h.overCapacity("big")
		h.hostFree(8000) // the other program has left
		if r := h.c.dryPlan(p); r.Action != PlanStart {
			t.Errorf("%s: plan %s (%s), want start", p, r.Action, r.Reason)
		}
		if got := h.c.statusDoc().View.Nodes[0]; got.EmptyMiB != 8000 || got.PlanBudgetMiB != 7800 {
			t.Errorf("status shows %d and %d MiB, want 8000 and 7800", got.EmptyMiB, got.PlanBudgetMiB)
		}
		h.release(h.ready(p))
	}
}

// The figure follows what the node shows free and no more: a little more
// free memory does not let in a request that does not fit, and less free
// memory does not lower it.
func TestEmpty_RisesOnlyToWhatIsFree(t *testing.T) {
	h, w := failedClaim(t)
	h.cancel(w)
	for _, tc := range []struct{ free, want int }{{5000, 5000}, {4000, 5000}, {5001, 5001}, {6199, 6199}, {3000, 6199}} {
		h.hostFree(tc.free)
		if got := h.c.emptyMiB("host-1", h.viewNode("host-1")); got != tc.want {
			t.Fatalf("%d MiB free: figure %d, want %d", tc.free, got, tc.want)
		}
		h.overCapacity("victim") // needs 6000 and 200 kept free
		h.overCapacity("big")
	}
	h.hostFree(6200)
	h.ready("victim")
}

// The figure stays while the node settles or something of ours has just left
// it, and while the node is gone or reports no figure.
func TestEmpty_KeptWhileTheFigureIsNotSettled(t *testing.T) {
	check := func(t *testing.T, h *harness, when string, want int) {
		t.Helper()
		if got := h.c.nodes["host-1"].emptyClaim; got != want {
			t.Fatalf("%s: figure %d, want %d", when, got, want)
		}
	}
	t.Run("settling", func(t *testing.T) {
		for _, s := range []settlePhase{setWaiting, setFetching, setFailed} {
			h, w := failedClaim(t)
			h.cancel(w)
			h.autoFetch = false
			ns := h.c.nodes["host-1"]
			ns.settle, ns.settleAt = s, h.clk.Now().Add(time.Hour)
			h.hostFree(8000)
			check(t, h, s.String(), 5000)
			ns.settle = setNone
			h.viewChanged()
			check(t, h, "after "+s.String(), 8000)
		}
	})
	t.Run("just released", func(t *testing.T) {
		h, w := failedClaim(t)
		h.cancel(w)
		h.c.nodes["host-1"].releasedAt = h.clk.Now()
		h.hostFree(8000)
		check(t, h, "in the window", 5000)
		h.advance(releaseWindow(h))
		check(t, h, "after the window", 8000)
	})
	t.Run("gone and back", func(t *testing.T) {
		h, w := failedClaim(t)
		h.cancel(w)
		h.nodes()
		h.viewChanged()
		h.advance(time.Minute)
		check(t, h, "gone", 5000)
		n := hostNode(8000)
		n.FreeUnknown = true
		h.nodes(n)
		h.viewChanged()
		check(t, h, "no reading", 5000)
		h.hostFree(8000)
		check(t, h, "back", 8000)
	})
}
