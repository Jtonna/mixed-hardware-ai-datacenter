package scheduler

import (
	"net/http"
	"testing"
	"time"
)

// What an eviction of a command profile gives back is what the node's free
// figure fell by since it was created, at most needs_mib and never above the
// free figure it started from. Memory another program took since counts as
// the victim's: the scheduler cannot tell them apart, so an eviction can be
// planned for a load that will not fit after it (the next test).
func TestEvictionCountsWhatTheNodeGaveUp(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		free, needs, took, other int // free before the load, the victim's needs_mib, what it took, what another program took since (below 0: gave back)
		need                     int // of the new request
		want                     PlanAction
	}{
		{"nothing else took memory", 7000, 5000, 2000, 0, 6500, PlanEvict},
		// 8000 in all, 3000 free now, only 2000 would come back
		{"another program took 3000", 8000, 6000, 2000, 3000, 7000, PlanEvict},
		{"another program took 3000, one more than fits", 8000, 6000, 2000, 3000, 4801, PlanEvict},
		{"another program took 2000", 8000, 6000, 2000, 2000, 7000, PlanEvict},
		{"no more than was free at the start", 7000, 6000, 2000, 3000, 6800, PlanEvict},
		{"no more than was free at the start, one more", 7000, 6000, 2000, 3000, 6801, PlanQueue},
		{"another program gave 2500 back", 7000, 5000, 2000, -2500, 6800, PlanEvict},
		{"another program gave 2500 back, one more", 7000, 5000, 2000, -2500, 6801, PlanQueue},
		{"no more than needs_mib", 8000, 2500, 5000, 0, 5300, PlanEvict},
		{"no more than needs_mib, one more", 8000, 2500, 5000, 0, 5301, PlanQueue},
	} {
		h := fleetHarness(t).nodes(hostNode(tc.free))
		h.command("victim", tc.needs)
		h.release(h.ready("victim"))
		h.hostFree(tc.free - tc.took - tc.other)
		h.advance(h.c.cfg.Defaults.MinHold + time.Second)
		h.command("big", tc.need)
		if r := h.c.dryPlan("big"); r.Action != tc.want {
			t.Errorf("%s: %s, want %s (%s)", tc.name, r.Action, tc.want, r.Reason)
		}
	}
}

// An eviction planned on too high a figure starts nothing: the request is
// placed again on the node's live free figure. It waits, starts when the
// memory is there, and is refused at queue_timeout when it never is.
func TestEvictionThatFreedTooLittleStartsNothing(t *testing.T) {
	setup := func() (*harness, *waiter) {
		h, w := failedClaim(t) // victim unloaded for big (7000), 5000 free
		if n := len(h.histTypes("loadStarted")); n != 1 {
			t.Fatalf("%d loads started, want the victim's only", n)
		}
		return h, w
	}

	h, w := setup()
	h.hostFree(7199) // 7000 and 200 kept free: one short
	h.advance(time.Minute)
	h.pending(w)
	h.wantState("big", "absent")
	h.hostFree(7200)
	h.healthy("big")
	h.release(h.granted(w))

	h, w = setup()
	h.advance(h.c.cfg.Defaults.QueueTimeout)
	h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	h.wantState("big", "absent")
	if n := len(h.histTypes("loadStarted")); n != 1 {
		t.Fatalf("%d loads started, want the victim's only", n)
	}
}
