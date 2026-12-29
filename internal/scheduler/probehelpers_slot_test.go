package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Review M3: a probe that waited for the one probe slot and did not get it
// never ran; that is not a failure of its key. Only a tool that ran keeps
// its failure for the backoff; a slot wait is tried again. A helper job's
// tool waits for the slot on its own clock, apart from the tool's limit.

// holdSlot takes the probe slot; the returned func gives it back.
func holdSlot(t *testing.T) func() {
	t.Helper()
	select {
	case probeSem <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("the probe slot is not free")
	}
	return func() { <-probeSem }
}

func TestProbe_SlotWaitIsNotAKeptFailure_Background(t *testing.T) {
	s, ph := asyncScheduler(t)
	clk := newFakeClock()
	s.opts.Clock = clk
	ph.deps.ProbeTimeout = 200 * time.Millisecond
	ctx := withProbeScope(context.Background(), "src")
	req := script.ProbeRequest{Engine: "toy", Build: "p1", Tool: probeToolName(), Args: []string{"echo"}}
	h := runHost{s: s, nodes: factsA(), profile: "p"}
	release := holdSlot(t)
	if _, pending, err := h.ProbeAsync(ctx, req); err != nil || pending != "it runs now (started)" {
		t.Fatalf("%q %v", pending, err)
	}
	select {
	case ev := <-s.events:
		if _, ok := ev.(evAsyncProbed); !ok {
			t.Fatalf("event %T", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer event")
	}
	s.wg.Wait()
	release()
	// held for one replan period (no hot loop), not for the failure backoff
	if _, pending, err := h.ProbeAsync(ctx, req); err != nil || pending != asyncNotRun {
		t.Fatalf("right after a slot wait: %q %v", pending, err)
	}
	clk.Advance(helperHoldFor)
	// the tool's own limit back to a normal one: what follows is the run,
	// which must not time out under -race on a loaded machine
	ph.deps.ProbeTimeout = 20 * time.Second
	// asked again: it runs again, not "failed 0s ago"
	if _, pending, err := h.ProbeAsync(ctx, req); err != nil || pending != "it runs now (started)" {
		t.Fatalf("after a slot wait: %q %v", pending, err)
	}
	<-s.events
	s.wg.Wait()
	if out, _, err := h.ProbeAsync(ctx, req); err != nil || out == nil {
		t.Fatalf("no answer once the slot was free: %v", err)
	}
}

func helperJobSpec() WorkerLaunchSpec {
	g := agentproto.GenericSpec{Engine: "toy", Build: "p1", Runtime: "program", Program: "serve"}
	return WorkerLaunchSpec{IID: 7, Workers: []WorkerTarget{{Node: "a", Generic: &g, Role: "w"}}}
}

func TestProbe_SlotWaitIsNotAKeptFailure_HelperJob(t *testing.T) {
	s, ph := asyncScheduler(t)
	ph.deps.ProbeTimeout = 200 * time.Millisecond
	defer func(d time.Duration) { helperSlotWait = d }(helperSlotWait)
	helperSlotWait = 150 * time.Millisecond
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	req := helperReq("a")
	release := holdSlot(t)
	s.async.begin("k")
	ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: req, spec: helperJobSpec()})
	release()
	if ev.err == nil || !strings.Contains(ev.err.Error(), "no probe slot free") || len(ev.failedNodes) != 0 {
		t.Fatalf("%+v", ev)
	}
	fkey := failureKey("sc", req.Engine, req.Build, req.Tool, "async", []string{"k"})
	if err := ph.recentFailure(fkey); err != nil {
		t.Fatalf("a slot wait was kept as a failure: %v", err)
	}
}

// The helper job's slot wait is its own: a slot taken for longer than the
// tool's limit still lets the job's tool run once it is free.
func TestProbe_HelperJobSlotWaitApartFromTheToolsLimit(t *testing.T) {
	s, ph := asyncScheduler(t)
	// a first run with a normal limit keeps the sandbox check (probeCheckEvery),
	// so the limit below is the tool's run only
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 0); err != nil {
		t.Fatal(err)
	}
	ph.deps.ProbeTimeout = 3 * time.Second
	defer func(d time.Duration) { helperSlotWait = d }(helperSlotWait)
	helperSlotWait = 30 * time.Second
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	release := holdSlot(t)
	go func() { time.Sleep(4 * time.Second); release() }() // longer than the tool's limit
	s.async.begin("k")
	ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: helperReq("a"), spec: helperJobSpec()})
	if ev.err != nil {
		t.Fatalf("%v", ev.err)
	}
	if _, ok := s.async.get("k"); !ok {
		t.Fatal("no answer")
	}
}

// Review S5: a helper whose program exits at start (worker_exited) most
// likely has bad args from its script: the failure is kept against the
// probe's key, and the node gets no cooldown that would keep every other
// script's helpers off it. A refusal by the agent still cools the node.
func TestHelpers_ExitAtStartFailsTheKeyNotTheNode(t *testing.T) {
	s, ph := asyncScheduler(t)
	fl := &fakeHelperLauncher{res: WorkerResult{Node: "a", Reason: ReasonWorkerExited, Message: "exit status 2: unknown flag -x"}}
	s.opts.Workers = fl
	req := helperReq("a")
	s.async.begin("k")
	ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: req, spec: helperJobSpec()})
	if ev.err == nil || len(ev.failedNodes) != 0 {
		t.Fatalf("%+v", ev)
	}
	fkey := failureKey("sc", req.Engine, req.Build, req.Tool, "async", []string{"k"})
	if err := ph.recentFailure(fkey); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("the key does not keep the failure: %v", err)
	}
	// an empty node in a result blames no node
	fl.res = WorkerResult{Reason: "internal_error", Message: "x"}
	s.async.begin("k2")
	if ev := s.runHelperJob(context.Background(), effHelperRun{job: 8, key: "k2", scope: "sc", req: req, spec: helperJobSpec()}); slices.Contains(ev.failedNodes, "") {
		t.Fatalf("an empty node was blamed: %+v", ev)
	}
}
