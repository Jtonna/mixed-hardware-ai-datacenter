package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A profile that names its nodes and can never fit them, not even with
// nothing of ours loaded on them, is refused before any victim is stopped
// (agent contract 11.2, CR-9). One that fits once the victims are gone is
// placed as usual: evict, wait for the node, check again on the real
// figures, start.

// fitFirstAgents has one shared-memory node "a" whose agent reports 13000
// MiB usable while it is empty (12000 after the headroom), and a profile
// "first" (3000 MiB) loaded and ready on it, idle and past its hold. While
// first is loaded the agent reports 10000 MiB usable. Profile "dev" names a
// and needs devNeed MiB.
func fitFirstAgents(t *testing.T, devNeed int) *harness {
	t.Helper()
	h := neverFitsAgents(t, devNeed)
	h.advance(31 * time.Second) // past min_hold
	h.wantState("first", "ready")
	return h
}

// nothingStopped: profile is still ready and no stop was sent to its engine
// or its other launches.
func (h *harness) nothingStopped(profile string) {
	h.t.Helper()
	h.wantState(profile, "ready")
	if in := h.inst(profile); in.victimOf != "" {
		h.t.Fatalf("%s was made a victim of %s", profile, in.victimOf)
	}
	if st := h.child(profile).stops; len(st) != 0 {
		h.t.Fatalf("%s's child was stopped: %v", profile, st)
	}
	if len(h.wstops) != 0 {
		h.t.Fatalf("worker launches stopped: %+v", h.wstops)
	}
}

// 1 and 5: dev needs 14691 MiB; a has 12000 MiB with nothing loaded. Refused
// at once (no time passes), first untouched, and the message names the
// node, the need and the figure with nothing loaded.
func TestFitFirst_RefusedBeforeEviction(t *testing.T) {
	h := fitFirstAgents(t, 14691)
	h.neverFitsRefused(h.request("dev"))
	h.nothingStopped("first")
	h.wantState("dev", "absent")
	if len(h.generics) != 1 { // first's own launch only
		t.Fatalf("%d launches, want 1", len(h.generics))
	}
	// Later requests are refused the same way; first keeps serving.
	h.neverFitsRefused(h.request("dev"))
	h.nothingStopped("first")
	h.granted(h.request("first"))
}

// 2: dev needs 11500 MiB, which fits a once first is gone: first is
// evicted, a settles, the check on the real figures passes and dev starts.
func TestFitFirst_FitsOnlyAfterEvictionStillEvicts(t *testing.T) {
	h := fitFirstAgents(t, 11500)
	h.autoExit = false
	w := h.request("dev")
	h.wantState("first", "stopping")
	h.wantClaim("dev", "a")
	h.pending(w)
	// first's memory comes back when it exits.
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 13000 })
	h.exitChild(h.inst("first").iid, instanceExit(0))
	h.step(evTick{})
	h.wantState("first", "absent")
	h.advance(3 * time.Second) // settle
	h.wantState("dev", "starting")
	if g := h.lastGeneric(); g.Node != "a" || g.Spec.ExpectMiB != 11500 {
		t.Fatalf("last launch %+v", g)
	}
	h.pending(w)
}

// 2, the final check stays: the "nothing loaded" figure is an estimate. Here
// a gives back less than first was expected to hold, so dev does not start
// after the eviction, on the real figures. It waits, and says the need and
// the figure; it is not refused as never fitting (#116).
func TestFitFirst_CheckAfterEvictionStays(t *testing.T) {
	h := fitFirstAgents(t, 11500)
	h.autoExit = false
	w := h.request("dev")
	h.wantState("first", "stopping")
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 12000 })
	h.exitChild(h.inst("first").iid, instanceExit(0))
	h.step(evTick{})
	h.advance(33 * time.Second)
	h.viewChanged()
	h.wantState("dev", "absent")
	if len(h.generics) != 1 {
		t.Fatalf("%d launches, want first's only", len(h.generics))
	}
	h.pending(w)
	if why := h.waitReasonOf("dev"); !strings.Contains(why, "11500 MiB") || !strings.Contains(why, "11000 MiB") {
		t.Fatalf("wait reason %q, want the need and the figure after the eviction", why)
	}
	// The memory comes back: dev starts.
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 13000 })
	h.viewChanged()
	h.advance(scriptReplan + time.Second)
	h.wantState("dev", "starting")
	h.healthy("dev")
	h.release(h.granted(w))
}

// 3: an unknown figure comes with FreeMiB 0. dev names a (figure unknown,
// nothing on it) and b (first loaded): dev queues; first is not stopped.
func TestFitFirst_UnknownFigureEvictsNothing(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 13000), laptop("b", 7000))
	h.placed("first", 3000, onNodes("b"))
	h.placed("dev", 6000, onNodes("a", "b"), splitAs(1, 1))
	h.release(h.ready("first"))
	h.view.modify("a", func(n *core.Node) { n.FreeUnknown, n.FreeMiB = true, 0 })
	h.view.modify("b", func(n *core.Node) { n.FreeMiB = 4000 })
	h.viewChanged()
	h.advance(31 * time.Second)
	h.wantState("first", "ready")

	w := h.request("dev")
	h.pending(w)
	h.noClaim("dev")
	h.advance(time.Minute)
	h.pending(w)
	h.nothingStopped("first")
}

// Automatic placement: an instance on a node that takes no new load (paused,
// or listed with an unplaced reason) is not evicted, because the node may not
// take the new load. Before, the victim was stopped and the new profile was
// then started on the paused node.
func TestFitFirst_NoEvictionForANodeThatTakesNoNewLoad(t *testing.T) {
	for _, why := range []string{UnplacedPaused, UnplacedProgramsNotReady} {
		t.Run(why, func(t *testing.T) {
			h := fleetHarness(t).nodes(smallNode("a", 2, 13000))
			h.placed("first", 3000)
			h.placed("other", 4000)
			h.release(h.ready("first"))
			if why == UnplacedPaused {
				h.view.modify("a", func(n *core.Node) { n.Paused = true })
			} else {
				h.view.setUnplaced("a", why)
			}
			h.viewChanged()
			h.advance(31 * time.Second)
			wo := h.request("other")
			h.advance(5 * time.Second)
			h.pending(wo)
			h.noClaim("other")
			h.nothingStopped("first")
			if len(h.generics) != 1 {
				t.Fatalf("%d launches, want first's only", len(h.generics))
			}
		})
	}
}
