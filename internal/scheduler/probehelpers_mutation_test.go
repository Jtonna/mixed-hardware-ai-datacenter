package scheduler

import (
	"context"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Tests for the five mutations of the R6a review that no test caught.

// mutation 1 (helperAdmit, n.Local): never on the scheduler's machine.
func TestHelpers_NeverOnTheSchedulersMachine(t *testing.T) {
	h, _ := scriptHarness(t)
	h.view.modify("a", func(n *core.Node) { n.Local = true })
	h.viewChanged()
	h.step(helperWantedOn("k", "s1", "a"))
	if why := h.lastHeld(); !strings.Contains(why, "the scheduler's own machine") {
		t.Fatalf("%q", why)
	}
	if len(h.helperRuns) != 0 {
		t.Fatal("ran on the scheduler's machine")
	}
}

// mutation 2 (helperProbed, agentHold): a helper whose stop was not
// confirmed may still run; its node is held, as after a pass.
func TestHelpers_UnconfirmedStopHoldsTheNode(t *testing.T) {
	for name, ev := range map[string]evHelperProbed{
		"unstopped":    {unstopped: []core.NodeID{"a"}},
		"stop unknown": {stopUnknown: true},
		"clean":        {},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := scriptHarness(t)
			h.step(helperWantedOn("k", "s1", "a", "d"))
			if len(h.helperRuns) != 1 {
				t.Fatalf("not admitted: %v", h.helperHeld)
			}
			ev.job = h.helperRuns[0].job
			h.step(ev)
			wantA := name != "clean"
			wantD := name == "stop unknown"
			if h.c.agentHeld("a") != wantA || h.c.agentHeld("d") != wantD {
				t.Fatalf("held a=%v d=%v, want %v %v", h.c.agentHeld("a"), h.c.agentHeld("d"), wantA, wantD)
			}
		})
	}
}

// mutation 3 (runHelperJob, noteFailure): a tool that ran and failed keeps
// its failure against the key for the backoff.
func TestHelpers_ToolFailureIsKept(t *testing.T) {
	s, ph := asyncScheduler(t)
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	req := helperReq("a")
	req.Args = []string{"fail"}
	s.async.begin("k")
	ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: req, spec: helperJobSpec()})
	if ev.err == nil || len(ev.failedNodes) != 0 {
		t.Fatalf("%+v", ev)
	}
	fkey := failureKey("sc", req.Engine, req.Build, req.Tool, "async", []string{"k"})
	if err := ph.recentFailure(fkey); err == nil {
		t.Fatal("the tool's failure was not kept")
	}
}

// mutation 5 (helperAdmit, ns.probing): a projection probe can still run on
// a node whose load ended while it ran; no helper goes there meanwhile.
func TestHelpers_NeverWhereAProjectionProbeRuns(t *testing.T) {
	h, _ := scriptHarness(t)
	h.c.ns("a").probing = 99
	h.step(helperWantedOn("k", "s1", "a"))
	if why := h.lastHeld(); !strings.Contains(why, "runs a projection probe") {
		t.Fatalf("%q", why)
	}
}

// The helper memory rule (llama-r6b-design.md): a helper on a shared-memory
// node whose free figures leave nothing above its watchdog floor is
// refused; the job does not start there to be refused by the agent.
func TestHelpers_SharedMemoryNodeAtItsFloorRefused(t *testing.T) {
	for _, free := range []int{100, 9000} {
		h, _ := scriptHarness(t)
		h.view.modify("a", func(n *core.Node) { n.SharedMemory, n.FreeMiB = true, free })
		h.viewChanged()
		h.step(helperWantedOn("k", "s1", "a"))
		refused := len(h.helperRuns) == 0
		if refused != (free == 100) {
			t.Fatalf("free %d: refused=%v %v", free, refused, h.helperHeld)
		}
		if refused && !strings.Contains(h.lastHeld(), "watchdog floor") {
			t.Fatalf("free %d: %q", free, h.lastHeld())
		}
	}
}
