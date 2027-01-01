package scheduler

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Zone facts (zonefacts.go): role and share per member, why a node is set
// aside, and when a claimed or settling node is free.

func sharesAddUp(t *testing.T, in InstanceStatus) {
	t.Helper()
	sum, hosts := 0.0, 0
	for _, m := range in.Nodes {
		sum += m.Share
		if m.Role == RoleHost {
			hosts++
		} else if m.Role != RoleHelper {
			t.Fatalf("member %s role %q", m.ID, m.Role)
		}
	}
	if math.Abs(sum-1) > 1e-9 {
		t.Fatalf("shares of %s add up to %v: %+v", in.Profile, sum, in.Nodes)
	}
	if hosts > 1 {
		t.Fatalf("%d hosts: %+v", hosts, in.Nodes)
	}
}

func instOf(t *testing.T, st Status, profile string) InstanceStatus {
	t.Helper()
	for _, in := range st.Instances {
		if in.Profile == profile {
			return in
		}
	}
	t.Fatalf("no instance %s in %+v", profile, st.Instances)
	return InstanceStatus{}
}

func TestZone_ServingNodeIsTheHostAndTheRestHelp(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000), smallNode("c", 5, 15000))
	h.placed("m", 8000, onNodes("b", "a", "c"), splitAs(40, 35, 25), func(p *core.Profile) { p.TTL = ptrDur(0) })
	h.release(h.ready("m"))
	in := instOf(t, h.c.statusDoc(), "m")
	if in.Host != HostOnNode || in.HostNode != "b" || in.Parallel != 1 || len(in.Nodes) != 3 {
		t.Fatalf("host %q %q parallel %d nodes %+v", in.Host, in.HostNode, in.Parallel, in.Nodes)
	}
	for _, m := range in.Nodes {
		if want := map[bool]string{true: RoleHost, false: RoleHelper}[m.ID == "b"]; m.Role != want || m.Share <= 0 {
			t.Fatalf("member %s: %s %v, want %s and a share", m.ID, m.Role, m.Share, want)
		}
	}
	sharesAddUp(t, in)
}

func TestZone_SingleNodeIsTheWholeModel(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.ready("m")
	in := instOf(t, h.c.statusDoc(), "m")
	if len(in.Nodes) != 1 || in.Nodes[0].Role != RoleHost || in.Nodes[0].Share != 1 {
		t.Fatalf("%+v", in.Nodes)
	}
}

func TestZone_SetAsideWhenTheAgentIsUnreachable(t *testing.T) {
	h := agentsPair(t)
	h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: ReasonAgentUnreachable, Message: "connect: refused"})
	st := h.c.statusDoc()
	if len(st.Quarantines) != 1 || st.Quarantines[0].Node != "b" || st.Quarantines[0].Reason != SetAsideAgentUnreachable ||
		st.Quarantines[0].Profile != "m" || st.Quarantines[0].Message != "connect: refused" {
		t.Fatalf("quarantines %+v", st.Quarantines)
	}
}

func TestZone_SetAsideReasonOfEveryCause(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{errWorkerHung, SetAsideWorkerHung},
		{errNodeLost, SetAsideNodeLost},
		{fmt.Errorf("wrapped: %w", errNodeLost), SetAsideNodeLost},
		{setAsideErr(SetAsidePreflight, "p", errBoom), SetAsidePreflight},
		{setAsideErr(SetAsideAgentUnreachable, "p", errors.New("x")), SetAsideAgentUnreachable},
		{errBoom, SetAsideOther},
	} {
		h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
		h.step(evTick{})
		h.c.quarantine("a", tc.cause)
		st := h.c.statusDoc()
		if len(st.Quarantines) != 1 || st.Quarantines[0].Reason != tc.want || st.Quarantines[0].Message != tc.cause.Error() {
			t.Fatalf("%v: %+v", tc.cause, st.Quarantines)
		}
	}
}

func nodeStatus(t *testing.T, st Status, id core.NodeID) NodeStatus {
	t.Helper()
	for _, n := range st.View.Nodes {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("no node %s", id)
	return NodeStatus{}
}

func TestZone_FreeInFromTheVictimsDrainStopAndSettle(t *testing.T) {
	h := twoBig(t)
	h.autoExit = false
	g := h.ready("big") // a request in flight: the victim drains
	h.request("other")
	h.advance(61 * time.Second)
	h.wantState("big", "draining")
	n := nodeStatus(t, h.c.statusDoc(), "a")
	if n.ClaimedBy != "other" || n.FreeBasis != FreeDraining || !n.FreeAt.IsZero() {
		t.Fatalf("draining: %+v", n)
	}
	h.release(g) // the drain ends; the victim stops
	h.wantState("big", "stopping")
	n = nodeStatus(t, h.c.statusDoc(), "a")
	if n.FreeBasis != FreeStopping || !n.FreeAt.Equal(h.clk.Now().Add(3*time.Second)) {
		t.Fatalf("stopping: %+v", n)
	}
	h.exit("big", 0) // stopped: the node settles
	n = nodeStatus(t, h.c.statusDoc(), "a")
	if n.FreeBasis != FreeSettling || !n.FreeAt.Equal(h.clk.Now().Add(3*time.Second)) || !n.FreeAt.Equal(n.SettleUntil) {
		t.Fatalf("settling: %+v", n)
	}
}

func TestZone_NoFreeTimeOnAnIdleOrHeldNode(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("m", 8000, onNodes("a"))
	h.step(evTick{})
	h.release(h.ready("m"))
	st := h.c.statusDoc()
	for _, id := range []core.NodeID{"a", "b"} {
		if n := nodeStatus(t, st, id); n.FreeBasis != "" || !n.FreeAt.IsZero() {
			t.Fatalf("%s: %+v", id, n)
		}
	}
}
