package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Why a request cannot be placed must be said precisely in /api/plan,
// /api/status and the eventual queue_timeout 503 (not just "does not fit").

func (h *harness) waitReasonOf(profile string) string {
	h.t.Helper()
	for _, e := range h.c.statusDoc().Queue {
		if e.Profile == profile {
			return e.WaitReason
		}
	}
	h.t.Fatalf("no queue entry for %s", profile)
	return ""
}

// A script names the node it needs; while that node takes no load for a
// reason that passes, the plan, the status and the queue_timeout answer all
// say which node and why.
func TestReason_NamedNodeTakesNoLoadNow(t *testing.T) {
	for why, set := range map[string]func(h *harness){
		"quarantined after a failure": func(h *harness) {
			for i := 0; i < 8; i++ {
				h.c.quarantine("a", errBoom) // 10 minutes
			}
		},
		"it has no address yet": func(h *harness) {
			h.view.modify("a", func(n *core.Node) { n.Addr = "" })
			h.viewChanged()
		},
	} {
		h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 3000))
		h.cfg.Defaults.QueueTimeout = 5 * time.Minute
		h.placed("m", 8000, onNodes("a"))
		h.step(evTick{})
		set(h)
		want := "node a, which takes no new load now: " + why
		r := h.plan("m")
		if r.Action != PlanQueue || !strings.Contains(r.Reason, want) || strings.Contains(r.Reason, "does not fit") {
			t.Fatalf("%s: plan = %+v", why, r)
		}
		w := h.request("m")
		if got := h.waitReasonOf("m"); !strings.Contains(got, want) {
			t.Fatalf("%s: status wait reason = %q", why, got)
		}
		h.advance(5 * time.Minute)
		e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
		if !strings.Contains(e.Message, want) {
			t.Fatalf("%s: message = %q", why, e.Message)
		}
	}
}

// A plain shortage keeps the placer's typed reason.
func TestReason_PlainNoFitKeepsPlacerReason(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("big", 12000)
	h.placed("other", 12000)
	h.ready("big")
	h.step(evTick{})
	r := h.plan("other")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "does not fit") {
		t.Fatalf("plan = %+v", r)
	}
}
