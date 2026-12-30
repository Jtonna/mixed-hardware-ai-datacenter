package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The reason a helper job was refused for is what the asking request shows:
// at its next replan, and beside "starting its helpers" when it asks again,
// until a job starts (review of PR 94, S2).
func TestProbeAsync_RefusalReasonIsShownAtTheNextReplan(t *testing.T) {
	s, _ := asyncScheduler(t)
	clk := newFakeClock()
	s.opts.Clock = clk
	ctx := withProbeScope(context.Background(), "src")
	run := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	const why = "queue_timeout is 1m0s"
	ask := func() string {
		t.Helper()
		_, pending, err := run.ProbeAsync(ctx, helperReq("a"))
		if err != nil {
			t.Fatal(err)
		}
		return pending
	}
	if p := ask(); p != "starting its helpers" {
		t.Fatalf("first run: %q", p)
	}
	w, _ := takeWanted(t, s)
	for round := 1; round <= 3; round++ {
		s.execHelpers(effHelperHeld{key: w.key, why: why})
		clk.Advance(scriptReplan)
		if p := ask(); p != why {
			t.Fatalf("round %d, the next replan: %q, want the reason", round, p)
		}
		if _, ok := takeWanted(t, s); ok {
			t.Fatal("asked again while the reason is held")
		}
		clk.Advance(scriptReplan)
		if p := ask(); !strings.HasPrefix(p, "starting its helpers") || !strings.Contains(p, why) {
			t.Fatalf("round %d, asked again: %q, want the last reason beside it", round, p)
		}
		if _, ok := takeWanted(t, s); !ok {
			t.Fatalf("round %d: not asked again", round)
		}
	}
	// an old reason is not shown to a request that comes much later
	s.execHelpers(effHelperHeld{key: w.key, why: why})
	clk.Advance(time.Hour)
	if p := ask(); p != "starting its helpers" {
		t.Fatalf("an hour later: %q", p)
	}
}

// A refusal is logged once per key and reason, not at every replan; a job
// that starts ends that, so a later refusal is logged again.
func TestHelpers_RefusalLoggedOncePerReason(t *testing.T) {
	const msg = "probe with helpers not started"
	h, _ := scriptHarness(t)
	refuse := func(key string, want int) {
		t.Helper()
		h.step(helperWantedOn(key, "s1", "a"))
		if n := len(h.logs.find(msg)); n != want {
			t.Fatalf("%d lines, want %d", n, want)
		}
	}
	limit := h.cfg.Defaults.QueueTimeout
	h.cfg.Defaults.QueueTimeout = time.Minute
	refuse("k", 1)
	refuse("k", 1)
	refuse("k2", 2)
	h.cfg.Defaults.QueueTimeout = 2 * time.Minute // another reason
	refuse("k", 3)
	h.cfg.Defaults.QueueTimeout = time.Minute
	refuse("k", 3)
	h.mustLog(msg, "profile", "asker", "tool", "fit")
	h.cfg.Defaults.QueueTimeout = limit
	refuse("k", 3) // it starts
	if len(h.helperRuns) != 1 {
		t.Fatal("the job did not start")
	}
	h.step(evHelperProbed{job: h.helperRuns[0].job})
	h.cfg.Defaults.QueueTimeout = time.Minute
	refuse("k", 4)
}

// Once a job of the key has started, an earlier refusal is not shown any
// more: it says nothing about the next start.
func TestProbeAsync_RefusalReasonGoesWhenAJobStarts(t *testing.T) {
	s, _ := asyncScheduler(t)
	clk := newFakeClock()
	s.opts.Clock = clk
	ctx := withProbeScope(context.Background(), "src")
	run := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	run.ProbeAsync(ctx, helperReq("a"))
	w, _ := takeWanted(t, s)
	s.execHelpers(effHelperHeld{key: w.key, why: "node a is not free"})
	clk.Advance(helperRefusedFor)
	run.ProbeAsync(ctx, helperReq("a"))
	takeWanted(t, s)
	s.execHelpers(effHelperRun{job: 7, key: w.key, scope: w.scope, req: w.req, spec: helperJobSpec()}) // no launcher: it ends at once
	<-s.events
	s.wg.Wait()
	if _, pending, err := run.ProbeAsync(ctx, helperReq("a")); err != nil || pending != "starting its helpers" {
		t.Fatalf("%q %v", pending, err)
	}
}
