package scheduler

import (
	"testing"
)

// The plan inputs carry, per node, the tier settings and budgets the
// placer reads and the held figure; per sized profile the provider's base
// need (before the estimate margin); nodes sorted by id, needs by name.
func TestPlanInputs(t *testing.T) {
	h := newHarness(t)
	h.cfg.Defaults.PlacementToleranceMiB = 128
	h.nodes(ps5("b", 2, 12000), ps5("a", 1, 9000), laptop("lap", 6000), hostNode(7000))
	h.llama("m", 9000)
	h.llama("unsized", 3000)
	h.viewChanged()
	h.c.dryPlan("m")

	doc := h.c.planInputs()
	var ids []string
	for _, n := range doc.Nodes {
		ids = append(ids, n.ID)
	}
	if got := ids; len(got) != 4 || got[0] != "a" || got[1] != "b" || got[2] != "host-1" || got[3] != "lap" {
		t.Fatalf("node order %v, want a b host-1 lap", got)
	}
	a := doc.Nodes[0]
	n, _ := h.c.node("a")
	if !a.SharedMemory || a.HeadroomMiB != 1000 || a.LinkMBs != 11 || a.SettleMS != 3000 || a.Hostname != "a" {
		t.Errorf("tier settings of a: %+v", a)
	}
	if a.LiveBudgetMiB != h.c.liveBudget("a", n) || a.PlanBudgetMiB != h.c.planBudget("a", n) {
		t.Errorf("budgets of a: %+v, want live %d plan %d", a, h.c.liveBudget("a", n), h.c.planBudget("a", n))
	}
	if a.HeldMiB == nil || *a.HeldMiB != h.c.steadyOf("a", -1) {
		t.Errorf("held figure of a: %v, want %d", a.HeldMiB, h.c.steadyOf("a", -1))
	}
	if !a.Free || doc.PlacementToleranceMiB != 128 || doc.Truncated {
		t.Errorf("a free %v, tolerance %d, truncated %v", a.Free, doc.PlacementToleranceMiB, doc.Truncated)
	}
	if len(doc.Needs) != 1 || doc.Needs[0].Profile != "m" || doc.Needs[0].BaseMiB != 9000 || !doc.Needs[0].Measured {
		t.Errorf("needs %+v, want only m: 9000 measured (unsized is not sized)", doc.Needs)
	}

	h.cfg.Defaults.PlacementToleranceMiB = 0
	if doc := h.c.planInputs(); doc.Nodes[0].HeldMiB != nil {
		t.Errorf("held figure without a tolerance: %d", *doc.Nodes[0].HeldMiB)
	}
}

// A fleet or a catalog over the bounds is cut, and the answer says so.
func TestPlanInputsAreBounded(t *testing.T) {
	h := newHarness(t)
	h.nodes(ps5("a", 1, 9000), ps5("b", 2, 9000), ps5("c", 3, 9000))
	h.llama("m", 1000)
	h.llama("n", 1000)
	h.viewChanged()
	h.c.dryPlan("m")
	h.c.dryPlan("n")
	defer func(n, k int) { maxPlanInputNodes, maxPlanInputNeeds = n, k }(maxPlanInputNodes, maxPlanInputNeeds)
	maxPlanInputNodes, maxPlanInputNeeds = 2, 1
	doc := h.c.planInputs()
	if len(doc.Nodes) != 2 || doc.Nodes[1].ID != "b" || len(doc.Needs) != 1 || doc.Needs[0].Profile != "m" || !doc.Truncated {
		t.Fatalf("bounded answer: %d nodes, needs %+v, truncated %v", len(doc.Nodes), doc.Needs, doc.Truncated)
	}
}
