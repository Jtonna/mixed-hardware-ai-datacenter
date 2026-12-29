package scheduler

import (
	"context"
	"log/slog"
	"os"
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
