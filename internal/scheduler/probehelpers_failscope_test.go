package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Forward review S1: a background probe (wait=False) keeps its failure under
// the asking profile and script text, never under a scope every profile
// shares. Otherwise a second profile with the same probe, or the same profile
// after its script is edited, finds a failure it never recorded: its run
// answers "ran no tool", the waiting entries are run again, and that repeats
// for the whole backoff (a hot replan loop).
//
// The bound: within one backoff window each profile and script text starts
// at most ONE background run of a failing probe (and so makes at most one
// evAsyncProbed replan); every later run of that scope gets the kept failure
// as an error, at once, with no background run.

// backgroundRuns asks h for req up to tries times and counts the background
// runs it started (each ends in one evAsyncProbed); it stops at the first
// error, which it returns.
func backgroundRuns(t *testing.T, s *Scheduler, h runHost, ctx context.Context, req script.ProbeRequest, tries int) (int, error) {
	t.Helper()
	runs := 0
	for i := 0; i < tries; i++ {
		_, pending, err := h.ProbeAsync(ctx, req)
		if err != nil {
			return runs, err
		}
		if pending != "it runs now (started)" {
			t.Fatalf("try %d: pending %q", i, pending)
		}
		runs++
		select {
		case ev := <-s.events:
			if _, ok := ev.(evAsyncProbed); !ok {
				t.Fatalf("event %T", ev)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("no answer event")
		}
		s.wg.Wait()
	}
	return runs, nil
}

func failingReq() script.ProbeRequest {
	return script.ProbeRequest{Engine: "toy", Build: "p1", Tool: probeToolName(), Args: []string{"fail"}}
}

func TestProbeAsync_FailureScopePerProfile_TwoProfilesShareAProbe(t *testing.T) {
	s, _ := asyncScheduler(t)
	ctx := withProbeScope(context.Background(), "the shared script")
	req := failingReq()
	for _, p := range []string{"p", "q"} {
		h := runHost{s: s, nodes: factsA(), profile: p}
		runs, err := backgroundRuns(t, s, h, ctx, req, 10)
		if runs != 1 {
			t.Fatalf("profile %s: %d background runs (replans) in one backoff window, want 1", p, runs)
		}
		if err == nil || !strings.Contains(err.Error(), "the tool says no") {
			t.Fatalf("profile %s: the kept failure is not its own: %v", p, err)
		}
	}
}

func TestProbeAsync_FailureScopePerProfile_EditedScript(t *testing.T) {
	s, _ := asyncScheduler(t)
	req := failingReq()
	h := runHost{s: s, nodes: factsA(), profile: "p"}
	for i, src := range []string{"script v1", "script v2"} {
		runs, err := backgroundRuns(t, s, h, withProbeScope(context.Background(), src), req, 10)
		if runs != 1 {
			t.Fatalf("script %d: %d background runs (replans) in one backoff window, want 1", i+1, runs)
		}
		if err == nil || !strings.Contains(err.Error(), "the tool says no") {
			t.Fatalf("script %d: %v", i+1, err)
		}
	}
}

// The helper job keeps its tool's failure under its own scope too: another
// scope's job of the same probe runs its tool, it does not refuse on a
// failure it never had.
func TestHelpers_FailureScopePerProfile(t *testing.T) {
	s, _ := asyncScheduler(t)
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	req := helperReq("a")
	req.Args = []string{"fail", "{addr:w}"}
	for i, sc := range []string{"p/x", "q/x"} {
		s.async.begin("k")
		ev := s.runHelperJob(context.Background(), effHelperRun{job: uint64(7 + i), key: "k", scope: sc, req: req, spec: helperJobSpec()})
		if ev.err == nil || !strings.Contains(ev.err.Error(), "the tool says no") || strings.Contains(ev.err.Error(), "failed ") {
			t.Fatalf("scope %s: %v", sc, ev.err)
		}
		if len(fl.specs) != i+1 {
			t.Fatalf("scope %s: %d launches", sc, len(fl.specs))
		}
	}
}

// A background probe whose tool did not run (here: no temporary folder can
// be made, which fails at once) keeps no failure; it is run at most once per
// replan period all the same, not once per answer.
func TestProbeAsync_ToolNotRunIsNoHotLoop(t *testing.T) {
	s, ph := asyncScheduler(t)
	clk := newFakeClock()
	s.opts.Clock = clk
	// a first run keeps the sandbox check, so the next ones get to the folder
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 0); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "/nonexistent/potluck-test")
	h := runHost{s: s, nodes: factsA(), profile: "p"}
	req := failingReq()
	ctx := withProbeScope(context.Background(), "src")
	for period := 1; period <= 2; period++ {
		for i := 0; i < 5; i++ {
			_, pending, err := h.ProbeAsync(ctx, req)
			if err != nil {
				t.Fatalf("period %d run %d: %v", period, i, err)
			}
			if i > 0 {
				if pending != asyncNotRun {
					t.Fatalf("period %d run %d: %q, want the held reason (a hot replan loop)", period, i, pending)
				}
				continue
			}
			if pending != "it runs now (started)" {
				t.Fatalf("period %d: %q", period, pending)
			}
			<-s.events
			s.wg.Wait()
		}
		clk.Advance(helperHoldFor)
	}
}
