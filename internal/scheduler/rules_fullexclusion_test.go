package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Full exclusion: the local node and one remote node in exclude_nodes. These
// tests pin today's behaviour (no change of behaviour comes with them).

// (e) exclude_nodes applies from the next decision after a configuration
// change: a model already loaded on the node keeps running and serving (also
// a forced one); nothing new is placed there once it is gone, and a forced
// profile is then refused.
func TestFullExclusion_LoadedInstanceKeepsRunning(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("f", 8000, onNodes("a"))
	h.release(h.ready("f"))
	h.wantNodes("f", "a")

	nc := cloneCfg(h.cfg)
	nc.ExcludeNodes = []string{"a"}
	nc.Revision = 2
	h.step(evConfig{cfg: nc})
	h.step(evTick{})
	if s := h.nodeStatus("a"); !s.Excluded || s.Eligible || s.Holder != "f" {
		t.Fatalf("a: %+v", s)
	}
	h.wantState("f", "ready")
	if r := h.plan("f"); r.Action != PlanServe {
		t.Fatalf("plan = %+v", r)
	}
	h.release(h.granted(h.request("f"))) // still served
	ttl := h.c.cfg.EffectiveTTL(h.inst("f").prof)
	h.advance(ttl - time.Minute)
	h.wantState("f", "ready") // not stopped by the exclusion
	if len(h.child("f").stops) != 0 {
		t.Fatalf("stopped: %v", h.child("f").stops)
	}

	// It goes as any idle model does (its TTL); then the forced profile is
	// refused for good.
	h.advance(2 * time.Minute)
	h.wantState("f", "absent")
	if r := h.plan("f"); r.Action != PlanReject || !strings.Contains(r.Reason, "named node a, which takes no new load: excluded by config") {
		t.Fatalf("plan = %+v", r)
	}
	e := h.failed(h.request("f"), http.StatusServiceUnavailable, ReasonNodeExcluded)
	if e.RetryAfter != 0 {
		t.Fatalf("error = %+v", e)
	}
}
