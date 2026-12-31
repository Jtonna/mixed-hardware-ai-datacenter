package scheduler

import (
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Worker health detection (design 8.4a): three channels per worker in use,
// a health state, and the effects of hung (log and quarantine only).

func (h *harness) nodeHealth(id core.NodeID) *WorkerHealthStatus {
	h.t.Helper()
	for _, n := range h.c.statusDoc().View.Nodes {
		if n.ID == id {
			return n.Health
		}
	}
	h.t.Fatalf("no node %s in the status", id)
	return nil
}

func (h *harness) wantHealth(id core.NodeID, state string) *WorkerHealthStatus {
	h.t.Helper()
	got := h.nodeHealth(id)
	if got == nil || got.State != state {
		h.t.Fatalf("node %s health = %+v, want state %s", id, got, state)
	}
	return got
}

func (h *harness) healthEvents() []*WorkerHealthEvent {
	var out []*WorkerHealthEvent
	for _, ev := range h.feedLog {
		if ev.Kind == FeedWorkerHealth {
			out = append(out, ev.Worker)
		}
	}
	return out
}

// The connect probe is off by default.
func TestWorkerHealth_ProbeIsOffByDefault(t *testing.T) {
	if got := config.DefaultDefaults().WorkerProbeInterval; got != 0 {
		t.Fatalf("default worker_probe_interval = %v, want 0", got)
	}
}
