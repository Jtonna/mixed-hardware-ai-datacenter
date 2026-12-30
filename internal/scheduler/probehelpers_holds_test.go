package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// slowStop is a launcher whose stop takes 10 s, longer than the hold.
type slowStop struct {
	*fakeHelperLauncher
	clk *fakeClock
}

func (f slowStop) StopWait(iid uint64) []core.NodeID {
	f.clk.Advance(10 * time.Second)
	return f.fakeHelperLauncher.StopWait(iid)
}

// A helper job whose tool did not run (here: no probe slot) is no failure
// and no start: its key is held for one replan period from the job's end
// (twice as long after each further one, up to helperHoldMax),
// so the runs its end causes do not start the helpers again at once, and
// it never uses up the start bounds (review of PR 94, S1).
func TestHelpers_ToolNotRunIsHeldAndNotCounted(t *testing.T) {
	s, ph := asyncScheduler(t)
	clk := newFakeClock()
	s.opts.Clock = clk
	defer func(d time.Duration) { helperSlotWait = d }(helperSlotWait)
	helperSlotWait = 50 * time.Millisecond
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = slowStop{fl, clk}
	ctx := withProbeScope(context.Background(), "src")
	run := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	req := helperReq("a")
	h, _ := scriptHarness(t)
	key := ""
	for try := 1; try <= helperStartsMax+1; try++ {
		if _, _, err := run.ProbeAsync(ctx, req); err != nil {
			t.Fatal(err)
		}
		w, ok := takeWanted(t, s)
		if !ok {
			t.Fatalf("try %d: the core was not asked", try)
		}
		key = w.key
		h.step(helperWantedOn(w.key, w.scope, "a"))
		if len(h.helperRuns) != try {
			t.Fatalf("try %d not admitted: %s", try, h.lastHeld())
		}
		release := holdSlot(t) // taken between the ask and the tool
		ev := s.runHelperJob(ctx, effHelperRun{job: 7, key: w.key, scope: w.scope, req: req, spec: helperJobSpec()})
		release()
		if ev.step != helperStepNotRun {
			t.Fatalf("step %q, %v", ev.step, ev.err)
		}
		if len(fl.stopped) != try {
			t.Fatalf("try %d: %d stops", try, len(fl.stopped))
		}
		ev.job, ev.stopFrom, ev.unstopped = h.helperRuns[try-1].job, time.Time{}, nil
		h.step(ev)
		if !h.c.nodes["a"].helperCool.IsZero() {
			t.Fatal("the node was cooled down")
		}
		// the run the job's end causes, and one just before the hold ends
		hold := min(helperHoldFor<<(try-1), helperHoldMax)
		for _, d := range []time.Duration{0, hold - time.Second} {
			clk.Advance(d)
			if _, pending, err := run.ProbeAsync(ctx, req); err != nil || pending != asyncNotRun {
				t.Fatalf("try %d, %v after the job: %q %v, want the held reason", try, d, pending, err)
			}
			if _, ok := takeWanted(t, s); ok {
				t.Fatalf("try %d: the helpers were asked for again at once", try)
			}
		}
		clk.Advance(time.Second)
		h.passStopSeenOn("a")
		h.advance(hold + time.Second)
		h.passStopSeenOn("a")
	}
	if err := ph.recentFailure(failureKey("p/"+probeScope(ctx), req.Engine, req.Build, req.Tool, "async", []string{key})); err != nil {
		t.Fatalf("kept as a failure: %v", err)
	}
}

// Only a job whose tool did not run is taken out of the start bounds: one
// whose tool failed counts.
func TestHelpers_FailedToolStillCounts(t *testing.T) {
	h, _ := scriptHarness(t)
	h.step(helperWantedOn("k", "s1", "a"))
	h.step(evHelperProbed{job: h.helperRuns[0].job, err: context.Canceled, step: helperStepTool, exit: 1})
	if n := len(h.c.helpers.starts); n != 1 {
		t.Fatalf("%d starts counted, want 1", n)
	}
}
