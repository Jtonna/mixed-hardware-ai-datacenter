package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Messages people see say "pool", never "fleet", with membership agents
// (config.PoolText); reason codes do not change.

func TestWording_NamedNodeAbsent(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	forcedProfile(h, "a", "ghost")
	h.knownAbsent(KnownAbsentNode{ID: "ghost"})
	h.viewChanged()
	w := h.request("f")
	h.advance(30 * time.Second)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
	if !strings.Contains(e.Message, "node ghost named by the script is absent from the pool (for 30s)") || strings.Contains(e.Message, "fleet") {
		t.Errorf("message %q", e.Message)
	}
}

func TestWording_SharedBudgetSourceIsTheAgent(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.step(evTick{})
	n, _ := h.c.node("a")
	if _, how := h.c.sharedBudget("a", n); how != "shared memory, headroom kept, from agent figures" {
		t.Errorf("%q", how)
	}
}

func TestWording_ExcludedNodeInPoolLog(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.cfg.ExcludeNodes = []string{"a"}
	h.step(evTick{})
	h.mustLog("excluded node in pool", "node", "a")
}
