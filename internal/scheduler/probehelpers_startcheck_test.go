package scheduler

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// What the probe's tool needs of this machine for the moment (the probe
// slot, a sandbox uid nothing else uses, a temporary folder) is checked
// before the core is asked for helpers: while it is missing the request
// waits with that reason, no helper starts and no history is written; once
// it is there the helpers start and the request gets its answer.

// blockedWindow asks for a probe with helpers as a waiting request does,
// every scriptReplan for the default queue_timeout, while block holds; then
// it calls unblock and takes the probe to its answer.
func blockedWindow(t *testing.T, want string, block func(*testing.T) (unblock func())) *capLog {
	t.Helper()
	s, ph := asyncScheduler(t)
	// a first run keeps the sandbox check, so it is not what refuses below
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 0); err != nil {
		t.Fatal(err)
	}
	clk := newFakeClock()
	s.opts.Clock = clk
	logs := &capLog{}
	s.opts.Logger = slog.New(logs)
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	h, _ := scriptHarness(t)
	ctx := withProbeScope(context.Background(), "src")
	run := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	req := helperReq("a")
	// pump is one run of the script and what the scheduler does with it
	pump := func() (out []byte, pending string) {
		t.Helper()
		out, pending, err := run.ProbeAsync(ctx, req)
		if err != nil {
			t.Fatalf("an error, want a wait: %v", err)
		}
		if w, ok := takeWanted(t, s); ok {
			n := len(h.helperRuns)
			h.step(helperWantedOn(w.key, w.scope, "a"))
			if len(h.helperRuns) == n {
				s.execHelpers(effHelperHeld{key: w.key, why: h.lastHeld()})
				return out, pending
			}
			ev := s.runHelperJob(ctx, effHelperRun{job: 7, key: w.key, scope: w.scope, req: req, spec: helperJobSpec()})
			ev.job, ev.stopFrom, ev.unstopped = h.helperRuns[n].job, time.Time{}, nil
			h.step(ev)
		}
		return out, pending
	}
	defer func(d time.Duration) { helperSlotWait = d }(helperSlotWait)
	helperSlotWait = 50 * time.Millisecond

	unblock := sync.OnceFunc(block(t))
	defer unblock()
	for at := time.Duration(0); at < 600*time.Second; at += scriptReplan {
		if _, pending := pump(); !strings.Contains(pending, want) {
			t.Fatalf("after %v: %q, want %q", at, pending, want)
		}
		clk.Advance(scriptReplan)
		h.advance(scriptReplan)
	}
	if len(fl.specs) != 0 || len(h.histTypes(history.TProbeHelpers)) != 0 {
		t.Fatalf("%d helper starts and %d history records, want none", len(fl.specs), len(h.histTypes(history.TProbeHelpers)))
	}
	unblock()
	helperSlotWait = helperSlotMax
	pump()
	if out, pending := pump(); out == nil {
		t.Fatalf("no answer once the probe could run: %q", pending)
	}
	if n := len(h.histTypes(history.TProbeHelpers)); len(fl.specs) != 1 || n != 2 {
		t.Fatalf("%d helper starts and %d records, want 1 and 2", len(fl.specs), n)
	}
	return logs
}

// A cause that comes only after the look (here: the slot is taken between
// the ask and the tool, every time) still costs a job, so each such job of a
// probe doubles its hold: at the default queue_timeout a waiting request
// makes at most 8 jobs, 16 history records, and still gets tries late in its
// wait. A tool that ran ends the doubling.
func TestHelpers_ToolNotRunHoldDoubles(t *testing.T) {
	s, _ := asyncScheduler(t)
	clk := newFakeClock()
	s.opts.Clock = clk
	s.opts.Workers = &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	defer func(d time.Duration) { helperSlotWait = d }(helperSlotWait)
	h, _ := scriptHarness(t)
	ctx := withProbeScope(context.Background(), "src")
	run := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	req := helperReq("a")
	key := ""
	job := func(blocked bool) evHelperProbed {
		t.Helper()
		helperSlotWait = helperSlotMax
		if blocked {
			helperSlotWait = 10 * time.Millisecond
			defer holdSlot(t)()
		}
		s.async.begin(key)
		return s.runHelperJob(ctx, effHelperRun{job: 7, key: key, scope: "p/" + probeScope(ctx), req: req, spec: helperJobSpec()})
	}
	var starts []time.Duration
	for at := time.Duration(0); at < 600*time.Second; at += scriptReplan {
		if _, _, err := run.ProbeAsync(ctx, req); err != nil {
			t.Fatal(err)
		}
		if w, ok := takeWanted(t, s); ok {
			key = w.key
			n := len(h.helperRuns)
			h.step(helperWantedOn(w.key, w.scope, "a"))
			if len(h.helperRuns) == n {
				t.Fatalf("after %v: refused: %s", at, h.lastHeld())
			}
			ev := job(true)
			ev.job, ev.stopFrom, ev.unstopped = h.helperRuns[n].job, time.Time{}, nil
			h.step(ev)
			h.passStopSeenOn("a")
			starts = append(starts, at/time.Second)
		}
		clk.Advance(scriptReplan)
		h.advance(scriptReplan)
		h.passStopSeenOn("a")
	}
	if want := []time.Duration{0, 5, 15, 35, 75, 155, 315, 475}; !slices.Equal(starts, want) {
		t.Fatalf("jobs after %d s, want %d", starts, want)
	}
	if n := len(h.histTypes(history.TProbeHelpers)); n != 16 {
		t.Fatalf("%d history records, want 16", n)
	}
	held := func() time.Duration {
		d := time.Duration(0)
		for ; s.async.heldReason(key, clk.Now().Add(d)) != ""; d += time.Second {
		}
		return d
	}
	if job(true); held() != helperHoldMax {
		t.Fatalf("hold %v, want at most %v", held(), helperHoldMax)
	}
	if ev := job(false); ev.err != nil {
		t.Fatal(ev.err)
	}
	if job(true); held() != helperHoldFor {
		t.Fatalf("hold %v after a tool that ran, want %v", held(), helperHoldFor)
	}
	job(true)
	clk.Advance(helperStartsWindow)
	if job(true); held() != helperHoldFor {
		t.Fatalf("hold %v long after the last one, want %v", held(), helperHoldFor)
	}
}

func TestHelpers_NoStartWhileTheProbeSlotIsTaken(t *testing.T) {
	blockedWindow(t, "another probe runs", func(t *testing.T) func() { return holdSlot(t) })
}

func TestHelpers_NoStartWithoutATemporaryFolder(t *testing.T) {
	logs := blockedWindow(t, "no temporary folder", func(t *testing.T) func() {
		old := os.Getenv("TMPDIR")
		t.Setenv("TMPDIR", "/nonexistent/potluck-test")
		return func() { t.Setenv("TMPDIR", old) }
	})
	if n := len(logs.find("probe with helpers not started: the tool cannot run now")); n != 1 {
		t.Fatalf("%d log lines, want 1", n)
	}
}
