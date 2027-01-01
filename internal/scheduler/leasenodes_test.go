package scheduler

import (
	"testing"
)

// The grant names the instance, its load session and its machines with
// their roles, for the request log: the host node first, the rest helpers.
func TestLease_CarriesInstanceSessionAndNodeRoles(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("m", 8000, onNodes("a", "b"), splitAs(1, 1))
	w := h.request("m")
	h.healthy("m")
	g := h.granted(w)
	in := h.inst("m")
	if g.Instance != in.iid || g.Session == "" || g.Session != in.sessionID {
		t.Fatalf("grant %+v, instance %d session %q", g, in.iid, in.sessionID)
	}
	if len(g.Nodes) != 2 || g.Nodes[0].ID != "a" || g.Nodes[0].Role != RoleHost || g.Nodes[1].ID != "b" || g.Nodes[1].Role != RoleHelper {
		t.Fatalf("nodes %+v", g.Nodes)
	}
	if g.Nodes[0].Name == "" {
		t.Fatal("no name")
	}
	h.release(g)
	// A second request shares the same slice (built once per instance).
	g2 := h.granted(h.request("m"))
	if &g2.Nodes[0] != &g.Nodes[0] {
		t.Fatal("lease nodes rebuilt per request")
	}
	h.release(g2)
}

// An instance's machines, host first, the same in the lease (the request
// log's row) and in the status: one node that runs the whole model, and a
// serving node with others beside it. In the lease the serving node counts
// as the whole model, since a script does not say how the model is shared
// out; the shares always add up to one.
func TestLease_ScriptHostFirst(t *testing.T) {
	for _, nodes := range [][]string{{"a"}, {"b", "a"}, {"a", "b", "c"}} {
		h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000), smallNode("c", 5, 15000))
		h.placed("m", 8000, onNodes(nodes...))
		g := h.ready("m")
		st := instOf(t, h.c.statusDoc(), "m").Nodes
		if len(g.Nodes) != len(nodes) || len(st) != len(nodes) {
			t.Fatalf("%v: lease %+v status %+v", nodes, g.Nodes, st)
		}
		sum := 0.0
		for i, id := range nodes {
			role, share := RoleHelper, 0.0
			if i == 0 {
				role, share = RoleHost, 1.0
			}
			if n := g.Nodes[i]; n.ID != id || n.Role != role || n.Share != share || n.Name == "" {
				t.Fatalf("%v: lease node %d %+v, want %s %s %v", nodes, i, n, id, role, share)
			}
			if string(st[i].ID) != id || st[i].Role != role {
				t.Fatalf("%v: status node %d %+v, want %s %s", nodes, i, st[i], id, role)
			}
			sum += g.Nodes[i].Share
		}
		if sum != 1 {
			t.Fatalf("%v: shares add up to %v", nodes, sum)
		}
		h.release(g)
	}
}

// In the status a member's share follows the memory budget it was placed
// with (0.50, 0.16 and 0.34 here), so a small node does not read as an equal
// part.
func TestStatus_SharesFollowTheBudgets(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000), smallNode("c", 5, 15000))
	h.placed("m", 8000, onNodes("a", "b", "c"))
	h.release(h.ready("m"))
	in := h.inst("m")
	for i, mib := range []int{44000, 14000, 29000} {
		in.placement.Nodes[i].BudgetMiB = mib
	}
	st := h.c.instStatus(in).Nodes
	for i, want := range []float64{44. / 87, 14. / 87, 29. / 87} {
		if d := st[i].Share - want; d > 1e-9 || d < -1e-9 {
			t.Errorf("node %d: share %v, want %v", i, st[i].Share, want)
		}
	}
	in.placement.Nodes[0].BudgetMiB, in.placement.Nodes[1].BudgetMiB, in.placement.Nodes[2].BudgetMiB = 0, 0, 0
	if s := h.c.instStatus(in).Nodes[0].Share; s != 1./3 {
		t.Errorf("without budgets: %v", s)
	}
}
