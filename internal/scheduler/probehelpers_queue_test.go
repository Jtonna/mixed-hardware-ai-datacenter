package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A request and a probe's helper job on one of its nodes: the request is
// only delayed, by at most helperJobMax; it is never refused because of the
// job. (A request that waits keeps jobs off its nodes:
// probehelpers_scriptwait_test.go.)

// pairAndHelpers is agentsPair with agents that report their memory.
func pairAndHelpers(t *testing.T) *harness {
	t.Helper()
	h := agentsPair(t)
	caps := []string{agentproto.CapGenericLaunch}
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"a": {Name: "a", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 15000},
		"b": {Name: "b", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 13000},
	}}
	return h
}

func TestHelpers_RequestOnlyDelayedByTheJob(t *testing.T) {
	h := pairAndHelpers(t)
	h.step(helperWantedOn("k", "s1", "b"))
	if len(h.helperRuns) != 1 {
		t.Fatalf("not admitted: %v", h.helperHeld)
	}
	w := h.request("m")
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
	now := h.clk.Now()
	for _, id := range []core.NodeID{"a", "b"} {
		h.view.modify(id, func(n *core.Node) { n.FigureAt, n.StopSeenAt, n.FiguresSinceStop = now, now, 2 })
	}
	h.advance(scriptReplan)
	h.viewChanged()
	if len(h.wlaunches) != 1 {
		t.Fatalf("the request did not load after the job: %d launches", len(h.wlaunches))
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}

func TestHelpers_NoJobWithAShortQueueTimeout(t *testing.T) {
	h := pairAndHelpers(t)
	h.cfg.Defaults.QueueTimeout = h.c.helperJobMax()
	h.step(helperWantedOn("k", "s1", "b"))
	if why := h.lastHeld(); !strings.Contains(why, "queue_timeout is") {
		t.Fatalf("%q", why)
	}
}
