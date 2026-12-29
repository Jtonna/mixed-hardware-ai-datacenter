package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A built-in (kind llama) request and a probe's helper job on one of its
// nodes (forward review N3): the request is only delayed, by at most
// helperJobMax; it is never refused because of the job.

// builtinAndHelpers is loopTight (llama profile "loop" forced on a and b,
// its projection kept) on nodes that take generic launches.
func builtinAndHelpers(t *testing.T) *harness {
	t.Helper()
	h := loopTight(t)
	caps := []string{agentproto.CapGenericLaunch}
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"a": {Name: "a", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 15000},
		"b": {Name: "b", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 13000},
	}}
	h.c.putProjection(h.keyedRow("loop", loopFits))
	return h
}

func TestHelpers_BuiltinRequestOnlyDelayedByTheJob(t *testing.T) {
	h := builtinAndHelpers(t)
	h.step(helperWantedOn("k", "s1", "b"))
	if len(h.helperRuns) != 1 {
		t.Fatalf("not admitted: %v", h.helperHeld)
	}
	w := h.request("loop")
	h.pending(w)
	if d := h.c.helperJobMax() - h.cfg.Defaults.WorkerStartTimeout; d != 195*time.Second {
		t.Fatalf("the job's bound is %v beyond worker_start_timeout; docs/script-profiles.md says 195 s", d)
	}
	h.advance(h.c.helperJobMax())
	h.pending(w)
	if len(h.wlaunches) != 0 {
		t.Fatal("a load started on the helper's node")
	}
	h.step(evHelperProbed{job: h.helperRuns[0].job})
	h.pending(w)
	h.passStopSeen()
	if len(h.wlaunches) != 1 {
		t.Fatalf("the request did not load after the job: %d launches", len(h.wlaunches))
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}

// A request that has waited already could run out of its queue_timeout
// behind a job that starts now, so none starts on a node it may use; the
// load then starts as without the probe.
func TestHelpers_NoJobOnANodeABuiltinRequestWaitsFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*core.Profile)
		held bool
	}{
		{"forced on it", func(*core.Profile) {}, true},
		{"no forced nodes", func(p *core.Profile) { p.ForceNodes, p.TensorSplit = nil, nil }, true},
		{"other tiers only", func(p *core.Profile) { p.ForceNodes, p.TensorSplit, p.AllowTiers = nil, nil, []int{99} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := builtinAndHelpers(t)
			p := *h.cfg.Profiles["loop"]
			tc.mod(&p)
			h.c.entries["loop"] = &entry{prof: &p, waiters: []*waiter{{profile: "loop", reply: make(chan answer, 2)}}}
			why := h.c.helperAdmit(helperWantedOn("k", "s1", "b"))
			if held := strings.Contains(why, "may be used by loop, which waits"); held != tc.held {
				t.Fatalf("held %v (%q), want %v", held, why, tc.held)
			}
		})
	}
	t.Run("the aged request loads", func(t *testing.T) {
		h := builtinAndHelpers(t)
		h.cfg.Defaults.DrainAfter = time.Hour // the model on a is busy: not evicted
		h.scripted("s", scriptOn("a", "chat", 2000, 0, "on_demand"))
		busy := h.request("s")
		h.healthy("s")
		g := h.granted(busy)
		w := h.request("loop")
		h.advance(500 * time.Second)
		h.pending(w)
		h.step(helperWantedOn("k", "s1", "b"))
		if len(h.helperRuns) != 0 {
			t.Fatal("a helper job started on a node the request waits for")
		}
		h.release(g)
		h.advance(150 * time.Second)
		if a, ok := h.peek(w); ok && a.err != nil || len(h.wlaunches) != 1 {
			t.Fatalf("%d launches, answered %v", len(h.wlaunches), a.err)
		}
	})
}

func TestHelpers_NoJobWithAShortQueueTimeout(t *testing.T) {
	h := builtinAndHelpers(t)
	h.cfg.Defaults.QueueTimeout = h.c.helperJobMax()
	h.step(helperWantedOn("k", "s1", "b"))
	if why := h.lastHeld(); !strings.Contains(why, "queue_timeout is") {
		t.Fatalf("%q", why)
	}
}
