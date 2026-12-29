package scheduler

import (
	"errors"
	"slices"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The added-host scan (extraHostCands, and fewerStages through it) takes a
// node only when it takes new load and may hold layers automatically: a
// paused node, or one in no_auto_nodes, is left out; the scheduler's
// machine hosts as before when no node may.

// scanHarness: m (20000 MiB) placed on a and b, neither of which can host,
// and c, idle with room, set by mod.
func scanHarness(t *testing.T, mod func(h *harness, c *core.Node)) *harness {
	t.Helper()
	h := autoHarness(t)
	c := ps5("c", 6, 15000)
	mod(h, &c)
	h.nodes(ps5("a", 2, 11000), ps5("b", 4, 11000), c)
	h.c.view = hostGateView{fakeView: h.view, no: map[core.NodeID]string{
		"a": "its agent does not advertise host_launch", "b": "its agent does not advertise host_launch"}}
	h.viewChanged()
	return h
}

// scanChoice is chooseHost on m placed on a and b, as a plan check (gate
// false) and as a start (gate true).
func scanChoice(t *testing.T, h *harness) (plan, start hostChoice) {
	t.Helper()
	p := h.cfg.Profiles["m"]
	pl := core.Placement{}
	for _, id := range []core.NodeID{"a", "b"} {
		n, ok := h.c.node(id)
		if !ok {
			t.Fatalf("no node %s", id)
		}
		pl.Nodes = append(pl.Nodes, core.PlacedNode{ID: id, Addr: n.Addr, BudgetMiB: h.c.liveBudget(id, n)})
	}
	return h.c.chooseHost(p, pl, false), h.c.chooseHost(p, pl, true)
}

func onC(ch hostChoice) bool {
	return ch.node == "c" || slices.ContainsFunc(ch.pl.Nodes, func(n core.PlacedNode) bool { return n.ID == "c" })
}

// requestOn is where a request for m loads: the host launch's node ("" for
// the scheduler's machine) and the instance's nodes.
func requestOn(t *testing.T, h *harness) (host core.NodeID, nodes []core.NodeID) {
	t.Helper()
	h.request("m")
	in := h.c.insts["m"]
	if in == nil {
		t.Fatal("no instance for m")
	}
	for _, n := range in.placement.Nodes {
		nodes = append(nodes, n.ID)
	}
	return in.placement.Host, nodes
}

func TestAutoHost_ScanLeavesOutAPausedNode(t *testing.T) {
	h := scanHarness(t, func(_ *harness, c *core.Node) { c.Paused = true })
	plan, start := scanChoice(t, h)
	if onC(plan) || onC(start) {
		t.Fatalf("paused c in the host choice: plan %q %+v (%s), start %q %+v", plan.node, plan.pl.Nodes, plan.why, start.node, start.pl.Nodes)
	}
	if host, nodes := requestOn(t, h); host != "" || slices.Contains(nodes, "c") {
		t.Fatalf("a request hosts on %q with %v, want the scheduler's machine with a and b", host, nodes)
	}
}

func TestAutoHost_ScanLeavesOutANoAutoNode(t *testing.T) {
	h := scanHarness(t, func(h *harness, _ *core.Node) { h.cfg.NoAutoNodes = []string{"c"} })
	plan, start := scanChoice(t, h)
	if onC(plan) || onC(start) {
		t.Fatalf("no_auto c in the host choice: plan %q %+v (%s), start %q %+v", plan.node, plan.pl.Nodes, plan.why, start.node, start.pl.Nodes)
	}
	if host, nodes := requestOn(t, h); host != "" || slices.Contains(nodes, "c") {
		t.Fatalf("a request hosts on %q with %v, want the scheduler's machine with a and b", host, nodes)
	}
}

// The control: c free and not in no_auto_nodes hosts, beside one worker.
func TestAutoHost_ScanTakesAFreeNode(t *testing.T) {
	h := scanHarness(t, func(*harness, *core.Node) {})
	plan, start := scanChoice(t, h)
	if plan.node != "c" || start.node != "c" {
		t.Fatalf("free c: plan %q (%s), start %q", plan.node, plan.why, start.node)
	}
	if host, _ := requestOn(t, h); host != "c" {
		t.Fatalf("a request hosts on %q, want c", host)
	}
}

// A request while c is paused: the load starts with its host on the
// scheduler's machine and is served; no host launch goes to c (whose
// agent would refuse it as paused, the error below).
func TestAutoHost_PausedNodeGetsNoHostLaunch(t *testing.T) {
	h := scanHarness(t, func(_ *harness, c *core.Node) { c.Paused = true })
	h.hostFail = errors.New("the agent of c refused the host launch: paused: the node is paused")
	w := h.request("m")
	l := h.lastLaunch()
	ids := map[core.NodeID]string{}
	for _, wt := range l.spec.Workers {
		ids[wt.Node] = "l-" + string(wt.Node)
	}
	h.step(evWorkersLaunched{iid: l.spec.IID, res: WorkerResult{LaunchIDs: ids}})
	for _, hs := range h.hosts {
		if hs.Node == "c" {
			t.Errorf("a host launch went to paused c")
		}
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		_, backedOff := h.c.backoffActive("m")
		t.Fatalf("the client got %d %s: %s; profile backed off: %v", a.err.Status, a.err.Reason, a.err.Message, backedOff)
	}
	h.healthy("m")
	h.granted(w)
}

// fewerStages weighs a smaller set beside an added host: m over a, b and d,
// with c outside the placement. Free, c hosts beside two of them (the
// fewest stages that fit); paused, it is not weighed.
func TestAutoHost_FewerStagesLeavesOutAPausedNode(t *testing.T) {
	for _, paused := range []bool{false, true} {
		h := autoHarness(t)
		c := ps5("c", 6, 15000)
		c.Paused = paused
		h.nodes(ps5("a", 2, 7000), ps5("b", 4, 7000), ps5("d", 8, 7000), c)
		h.viewChanged()
		p := h.cfg.Profiles["m"]
		pl := core.Placement{}
		for _, id := range []core.NodeID{"a", "b", "d"} {
			n, _ := h.c.node(id)
			pl.Nodes = append(pl.Nodes, core.PlacedNode{ID: id, Addr: n.Addr, BudgetMiB: h.c.liveBudget(id, n)})
		}
		ch := h.c.chooseHost(p, pl, false)
		switch {
		case !paused && (ch.node != "c" || len(ch.pl.Nodes) != 3):
			t.Fatalf("free c: host %q on %+v (%s), want c beside two workers", ch.node, ch.pl.Nodes, ch.why)
		case paused && onC(ch):
			t.Fatalf("paused c: host %q on %+v (%s)", ch.node, ch.pl.Nodes, ch.why)
		}
	}
}
