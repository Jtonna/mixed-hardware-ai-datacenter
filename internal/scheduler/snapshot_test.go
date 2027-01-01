package scheduler

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

func TestRunning_DrainingShownAsReady_CmdRendered(t *testing.T) {
	h := twoBig(t)
	g := h.ready("big")
	h.request("other")
	h.advance(61 * time.Second)
	h.wantState("big", "draining")
	got := h.c.runningList()
	if len(got) != 1 || got[0].Profile != "big" || got[0].State != RunningReady || !got[0].ReadySince.Equal(t0) {
		t.Fatalf("running %+v", got)
	}
	if got[0].Cmd != "serve --port '{port}'" {
		t.Fatalf("cmd %q", got[0].Cmd)
	}
	_ = g
}

func TestRunning_StartingAndStopping(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("m", 8000)
	h.placed("n", 8000)
	h.autoExit = false
	h.release(h.ready("m"))
	h.step(evUnload{profile: "m"})
	h.autoStart = false
	h.request("n")
	got := h.c.runningList()
	if len(got) != 2 || got[0].State != RunningStopping || got[1].State != RunningStarting {
		t.Fatalf("running %+v", got)
	}
	if !strings.HasPrefix(got[1].Cmd, "serve ") {
		t.Fatalf("provisional cmd %q", got[1].Cmd)
	}
}

func TestProfiles_EveryProfileWithState(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.placed("idle", 8000)
	h.ready("m")
	got := h.c.profileStates()
	want := []ProfileState{{Name: "idle", State: RunningStopped}, {Name: "m", State: RunningReady, ReadySince: t0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("profiles %+v", got)
	}
}

func TestUpstream_ReadyOrDrainingOnly(t *testing.T) {
	h := twoBig(t)
	h.autoStart = false
	h.request("big")
	if _, ok := h.c.upstream("big"); ok {
		t.Fatalf("upstream while starting")
	}
	h.completeStarts()
	h.healthy("big")
	if a, ok := h.c.upstream("big"); !ok || a != "192.0.2.2:50070" {
		t.Fatalf("upstream %q %v", a, ok)
	}
	h.request("other")
	h.advance(61 * time.Second)
	h.wantState("big", "draining")
	if _, ok := h.c.upstream("big"); !ok {
		t.Fatalf("no upstream while draining")
	}
}

func TestStatus_QueueClaimsQuarantinesBackoffsView(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("big", 12000, onNodes("a"))
	h.placed("other", 12000, onNodes("a"))
	h.placed("bad", 8000, onNodes("b"))
	g := h.ready("big")
	h.request("other")
	h.advance(61 * time.Second)
	h.request("bad")
	h.exit("bad", 1)
	h.c.quarantine("b", errBoom)
	st := h.c.statusDoc()
	if len(st.Queue) != 1 || st.Queue[0].Profile != "other" || !st.Queue[0].Claimed ||
		!reflect.DeepEqual(st.Queue[0].Claim, []core.NodeID{"a"}) || !reflect.DeepEqual(st.Queue[0].Victims, []string{"big"}) {
		t.Fatalf("queue %+v", st.Queue)
	}
	if len(st.Backoffs) != 1 || st.Backoffs[0].Profile != "bad" {
		t.Fatalf("backoffs %+v", st.Backoffs)
	}
	if len(st.Quarantines) != 1 || st.Quarantines[0].Node != "b" {
		t.Fatalf("quarantines %+v", st.Quarantines)
	}
	if len(st.View.Nodes) != 2 || st.View.Stale || st.View.Nodes[0].Holder != "big" || st.View.Nodes[0].ClaimedBy != "other" ||
		st.View.Nodes[0].PlanBudgetMiB != 15000 {
		t.Fatalf("view %+v", st.View)
	}
	if st.Instances[0].State != "draining" || st.Instances[0].VictimOf != "other" {
		t.Fatalf("instance %+v", st.Instances[0])
	}
	_ = g
}

func TestPlan_DryRunChangesNothing(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 9000))
	h.placed("big", 12000)
	h.placed("small", 7000)
	h.placed("huge", 20000)
	h.placed("never", 90000)
	g := h.ready("big") // on a
	before := h.c.statusDoc()

	if r := h.plan("big"); r.Action != PlanServe {
		t.Fatalf("big: %+v", r)
	}
	if r := h.plan("small"); r.Action != PlanStart || len(r.Placement) != 1 || r.Placement[0].ID != "b" {
		t.Fatalf("small: %+v", r)
	}
	if r := h.plan("huge"); r.Action != PlanQueue || r.Reason == "" {
		t.Fatalf("huge (big busy, within hold): %+v", r)
	}
	if after := h.c.statusDoc(); !reflect.DeepEqual(before, after) {
		t.Fatalf("dry run while big is busy changed state:\nbefore %+v\nafter  %+v", before, after)
	}
	h.release(g)
	h.advance(30 * time.Second)
	before = h.c.statusDoc()
	if r := h.plan("huge"); r.Action != PlanEvict || len(r.Victims) != 1 || r.Victims[0].Profile != "big" || r.Victims[0].Busy {
		t.Fatalf("huge (big idle): %+v", r)
	}
	if r := h.plan("never"); r.Action != PlanReject || !strings.Contains(r.Reason, "cluster capacity 30000 MiB") {
		t.Fatalf("never: %+v", r)
	}
	after := h.c.statusDoc()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("dry run changed state:\nbefore %+v\nafter  %+v", before, after)
	}
}

// An instance that has not started yet has no port: /running must not show a
// fake "--port 0". A script's command keeps its placeholder; a command
// profile's line is not shown.
func TestRunning_NoFakePortBeforeTheStart(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), hostNode(8000))
	h.placed("m", 8000)
	h.command("x", 2000)
	h.autoStart = false
	h.request("m")
	h.request("x")
	got := h.c.runningList()
	if len(got) != 2 {
		t.Fatalf("running %+v", got)
	}
	if m := got[0]; m.Profile != "m" || m.Cmd != "serve --port '{port}'" {
		t.Errorf("m's cmd before the start %q", m.Cmd)
	}
	if got[1].Cmd != "" {
		t.Errorf("x's cmd before the start %q, want empty", got[1].Cmd)
	}
}
