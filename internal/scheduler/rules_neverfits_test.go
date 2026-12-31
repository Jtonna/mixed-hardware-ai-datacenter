package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A profile that names its nodes and can never fit them, not even with
// nothing loaded on them, is refused when the request arrives and each time
// its queue entry is looked at again: the answer does not depend on
// min_hold, on a request in flight on the holder, or on a claim. A named
// node that is absent, offline, unplaced (re-registering and the like) or
// has an unknown memory figure keeps the request waiting.

// neverFitsAgents is fitFirstAgents without the wait past min_hold: first
// (3000 MiB) is ready on shared-memory node a (13000 MiB empty, 12000 after
// the headroom; 10000 while first is loaded) and dev, which names a, needs
// devNeed MiB.
func neverFitsAgents(t *testing.T, devNeed int) *harness {
	t.Helper()
	h := fleetHarness(t).nodes(psNode("a", 2, 12000))
	h.placed("first", 3000)
	h.placed("dev", devNeed, onNodes("a"))
	h.release(h.ready("first"))
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 10000 })
	h.viewChanged()
	h.wantState("first", "ready")
	return h
}

// neverFitsRefused: dev is refused at once, for good, with the node, the
// need and what the node holds with nothing loaded; no entry stays, and the
// dry-run plan gives the same answer with the same words.
func (h *harness) neverFitsRefused(w *waiter) *Error {
	h.t.Helper()
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	for _, want := range []string{"never fit node a", "14691 MiB", "12000 MiB"} {
		if !strings.Contains(e.Message, want) {
			h.t.Fatalf("message %q lacks %q", e.Message, want)
		}
	}
	h.noEntry("dev")
	if rep := h.plan("dev"); rep.Action != PlanReject || rep.Reason != e.Message {
		h.t.Fatalf("plan %s %q, want reject %q", rep.Action, rep.Reason, e.Message)
	}
	return e
}

// The holder is younger than min_hold: refused, not left waiting for
// queue_timeout.
func TestNeverFits_HolderYoungerThanMinHold(t *testing.T) {
	h := neverFitsAgents(t, 14691)
	if rep := h.plan("dev"); rep.Action != PlanReject {
		t.Fatalf("plan before the request: %+v", rep)
	}
	h.neverFitsRefused(h.request("dev"))
	h.nothingStopped("first")
	h.mustLog("script load refused", "profile", "dev", "reason", string(ReasonDoesNotFit))
}

// The holder has a request in flight (past min_hold): nothing waits for
// drain_after and nothing drains.
func TestNeverFits_HolderWithRequestInFlight(t *testing.T) {
	h := neverFitsAgents(t, 14691)
	g := h.granted(h.request("first"))
	h.advance(31 * time.Second)
	h.neverFitsRefused(h.request("dev"))
	h.nothingStopped("first")
	if in := h.inst("first"); in.inFlight != 1 {
		t.Fatalf("first in flight %d", in.inFlight)
	}
	h.release(g)
}

// Another entry has claimed the named node (first is being stopped for it):
// dev is refused at once instead of waiting behind that claim.
func TestNeverFits_NodeClaimedByAnotherEntry(t *testing.T) {
	h := neverFitsAgents(t, 14691)
	h.placed("mid", 12000, onNodes("a"))
	h.autoExit = false
	h.advance(31 * time.Second)
	wm := h.request("mid")
	h.wantClaim("mid", "a")
	h.wantState("first", "stopping")
	h.neverFitsRefused(h.request("dev"))
	h.pending(wm)
	h.wantClaim("mid", "a")
}

// A request that waited (the named node was re-registering, so unplaced) is
// refused when its entry is looked at again once the node is back.
func TestNeverFits_RefusedWhileWaiting(t *testing.T) {
	h := neverFitsAgents(t, 14691)
	h.view.setUnplaced("a", UnplacedProgramsNotReady)
	h.viewChanged()
	w := h.request("dev")
	h.pending(w)
	if rep := h.plan("dev"); rep.Action == PlanReject {
		t.Fatalf("plan while a is unplaced: %+v", rep)
	}
	h.view.setUnplaced("a", "")
	h.viewChanged()
	h.neverFitsRefused(w)
	h.nothingStopped("first")
	h.mustLog("script load refused", "profile", "dev", "reason", string(ReasonDoesNotFit))
}

// Waits, not refusals: a named node absent, offline, or with an unknown
// memory figure. The other named node holds first (young), so the check
// would refuse if it ran.
func TestNeverFits_UnknownOrAbsentNodesWait(t *testing.T) {
	cases := map[string]func(h *harness){
		"absent": func(h *harness) { h.knownAbsent(KnownAbsentNode{ID: "c"}) },
		"offline": func(h *harness) {
			h.view.set(ps5("c", 3, 13000))
			h.view.modify("c", func(n *core.Node) { n.Online = false })
		},
		"unknown": func(h *harness) {
			h.view.set(ps5("c", 3, 13000))
			h.view.modify("c", func(n *core.Node) { n.FreeUnknown, n.FreeMiB = true, 0 })
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := neverFitsAgents(t, 14691)
			h.placed("dev", 20000, onNodes("a", "c"), splitAs(1, 1))
			setup(h)
			h.viewChanged()
			w := h.request("dev")
			h.pending(w)
			if rep := h.plan("dev"); rep.Action != PlanQueue {
				t.Fatalf("plan %+v", rep)
			}
			h.wantState("first", "ready")
		})
	}
}

// A profile that fits once the holder is gone still waits for min_hold and
// is then placed by eviction.
func TestNeverFits_FitsAfterEvictionStillWaits(t *testing.T) {
	h := neverFitsAgents(t, 11500) // fits a (12000 after the headroom) once first is gone
	w := h.request("dev")
	h.pending(w)
	h.wantState("first", "ready")
	if rep := h.plan("dev"); rep.Action != PlanQueue {
		t.Fatalf("plan %+v", rep)
	}
	h.advance(31 * time.Second)
	h.wantClaim("dev", "a")
}

// A command profile too big for the idle local node is refused at once.
func TestNeverFits_CommandOnTheIdleMachine(t *testing.T) {
	for _, reserve := range []bool{false, true} {
		h := fleetHarness(t).nodes(hostNode(7000), psNode("a", 2, 12643))
		if reserve {
			reserveOn(h.cfg, 256)
		}
		h.command("c", 9000)
		h.viewChanged()
		if r := h.plan("c"); r.Action != PlanReject {
			t.Fatalf("reserve %v: plan %s (%s)", reserve, r.Action, r.Reason)
		}
		w := h.request("c")
		if a, ok := h.peek(w); !ok || a.err == nil {
			t.Fatalf("reserve %v: not refused at once", reserve)
		}
	}
}
