package scheduler

import (
	"strings"
	"testing"
)

// Finding A: a plan that queues only because the node it needs was just
// unpaused (its agent is told with the next heartbeat) says so. The action
// stays queue; placement is unchanged.
func TestPlan_UnpausePendingOfANamedNodeIsSaid(t *testing.T) {
	h := fleetHarness(t)
	a, b := smallNode("node-a", 1, 9000), smallNode("node-b", 2, 13000)
	a.Paused = true                         // paused: takes no load
	b.Paused, b.UnpausePending = true, true // unpaused, the agent not told yet
	h.nodes(a, b)
	h.placed("m", 10000) // fits node-b only
	h.placed("f", 6000, onNodes("node-b"))
	h.viewChanged()

	if r := h.plan("m"); r.Action != PlanQueue {
		t.Fatalf("asking fleet.place: %s %q", r.Action, r.Reason)
	}
	const pending = "its unpause has not reached its agent yet"
	if r := h.plan("f"); r.Action != PlanQueue || !strings.Contains(r.Reason, pending) || !strings.Contains(r.Reason, "node-b") {
		t.Fatalf("named: %s %q", r.Action, r.Reason)
	}

	// Only a plain pause in the way: no such promise.
	b.UnpausePending = false
	h.nodes(a, b)
	h.viewChanged()
	for _, p := range []string{"m", "f"} {
		if r := h.plan(p); r.Action == PlanStart || strings.Contains(r.Reason, "unpause") && !strings.Contains(r.Reason, "until the operator unpauses") {
			t.Fatalf("%s, paused: %s %q", p, r.Action, r.Reason)
		}
	}

	// Once the agent is told the plan starts, on the same node.
	b.Paused = false
	h.nodes(a, b)
	h.viewChanged()
	for _, p := range []string{"m", "f"} {
		if r := h.plan(p); r.Action != PlanStart || len(r.Placement) != 1 || r.Placement[0].ID != "node-b" {
			t.Fatalf("%s, after: %s %+v", p, r.Action, r.Placement)
		}
	}
}
