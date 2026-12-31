package scheduler

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Scheduling is observable in the log: one structured line per event,
// emitted from the core's step function. These tests assert on messages and
// attribute keys through a capturing handler, never on formatting.

func (h *harness) mustLog(msg string, match ...any) logRec {
	h.t.Helper()
	got := h.logs.find(msg, match...)
	if len(got) == 0 {
		var all []string
		for _, r := range h.logs.all() {
			all = append(all, r.Msg)
		}
		h.t.Fatalf("no log %q matching %v; have: %s", msg, match, strings.Join(all, " | "))
	}
	return got[0]
}

func (h *harness) mustHaveAttrs(r logRec, keys ...string) {
	h.t.Helper()
	for _, k := range keys {
		if _, ok := r.Attrs[k]; !ok {
			h.t.Fatalf("log %q lacks attr %q: %v", r.Msg, k, r.Attrs)
		}
	}
}

func (h *harness) logIndex(msg string) int {
	for i, r := range h.logs.all() {
		if r.Msg == msg {
			return i
		}
	}
	return -1
}

func TestLog_StartupSequenceOfAScript(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 8000)
	w := &waiter{profile: "m", alias: true, reply: make(chan answer, 2)}
	h.step(evAcquire{w: w})
	h.healthy("m")
	h.granted(w)

	e := h.mustLog("queue entry created", "profile", "m", "alias", true, "waiters", 1)
	if e.Level != slog.LevelInfo {
		t.Errorf("level %v", e.Level)
	}
	h.mustHaveAttrs(h.mustLog("placement chosen", "profile", "m"), "nodes")
	h.mustLog("starting generic launch", "profile", "m")
	h.mustLog("child started", "profile", "m")
	h.mustHaveAttrs(h.mustLog("instance ready", "profile", "m"), "load_duration")

	order := []string{"queue entry created", "placement chosen", "starting generic launch", "child started", "instance ready"}
	last := -1
	for _, m := range order {
		i := h.logIndex(m)
		if i <= last {
			t.Fatalf("%q out of order (index %d after %d)", m, i, last)
		}
		last = i
	}
}

func TestLog_EvictionClaimStopAndStopped(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m1", 12000)
	h.placed("m2", 12000)
	g := h.ready("m1")
	h.release(g)
	h.request("m2")
	h.advance(61 * time.Second)

	cl := h.mustLog("claim made", "profile", "m2")
	h.mustHaveAttrs(cl, "nodes", "victims")
	if got := cl.Attrs["victims"]; !strings.Contains(strings.Join(toStrings(got), ","), "m1") {
		t.Errorf("victims = %v", got)
	}
	h.mustLog("instance stopping", "profile", "m1", "reason", "evicted for m2")
	st := h.mustLog("instance stopped", "profile", "m1", "requests_served", 1)
	h.mustHaveAttrs(st, "loaded_for", "reason")
}

func toStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []core.NodeID:
		var out []string
		for _, n := range x {
			out = append(out, string(n))
		}
		return out
	}
	return nil
}

func TestLog_VictimDraining(t *testing.T) {
	h := twoBig(t)
	h.autoExit = false
	h.ready("big")
	h.request("other")
	h.advance(61 * time.Second)
	h.wantState("big", "draining")
	d := h.mustLog("victim draining", "profile", "big", "reason", "evicted for other", "in_flight", 1)
	h.mustHaveAttrs(d, "entry")
}

func TestLog_LoadFailureBackoffStartAndEnd(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 8000)
	h.request("m")
	h.exit("m", 1)
	lf := h.mustLog("load failed", "profile", "m")
	if lf.Level != slog.LevelError {
		t.Errorf("level %v, want ERROR", lf.Level)
	}
	h.mustHaveAttrs(lf, "reason", "exit", "last_lines")
	if !strings.Contains(lf.Attrs["exit"].(string), "exit code 1") || !strings.Contains(lf.Attrs["last_lines"].(string), "out of memory") {
		t.Errorf("attrs %v", lf.Attrs)
	}
	bo := h.mustLog("profile backed off", "profile", "m")
	if bo.Level != slog.LevelWarn {
		t.Errorf("level %v", bo.Level)
	}
	h.mustHaveAttrs(bo, "for", "until")
	if len(h.logs.find("profile backoff ended")) != 0 {
		t.Fatal("backoff ended too early")
	}
	h.advance(61 * time.Second)
	h.mustLog("profile backoff ended", "profile", "m")
}

func TestLog_AgentUnreachableQuarantineReleaseAndReturn(t *testing.T) {
	h := agentsPair(t)
	h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: ReasonAgentUnreachable, Message: "connect: refused"})
	q := h.mustLog("node quarantined", "node", "b")
	if q.Level != slog.LevelWarn {
		t.Errorf("level %v", q.Level)
	}
	h.mustHaveAttrs(q, "until", "for")
	h.mustLog("instance returned", "profile", "m")
	if len(h.logs.find("node released from quarantine")) != 0 {
		t.Fatal("released too early")
	}
	h.advance(31 * time.Second)
	r := h.mustLog("node released from quarantine", "node", "b")
	if r.Level != slog.LevelInfo {
		t.Errorf("level %v", r.Level)
	}
}

func TestLog_QueueTimeoutWarns(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.cfg.Defaults.ForcedNodeGrace = time.Hour // keep the fail-fast out of this test
	h.placed("f", 8000, onNodes("ghost"))
	h.knownAbsent(KnownAbsentNode{ID: "ghost"})
	h.viewChanged()
	h.request("f")
	h.advance(601 * time.Second)
	qt := h.mustLog("queue timeout", "profile", "f")
	if qt.Level != slog.LevelWarn {
		t.Errorf("level %v", qt.Level)
	}
	h.mustHaveAttrs(qt, "waited", "reason", "detail")
}

func TestLog_NodeLossIsError(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 8000)
	h.autoExit = false
	h.ready("m")
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(31 * time.Second)
	nl := h.mustLog("node lost", "profile", "m", "node", "a")
	if nl.Level != slog.LevelError {
		t.Errorf("level %v", nl.Level)
	}
	h.mustLog("instance stopping", "profile", "m", "reason", "node loss")
}

func TestLog_StopReasonsTTLAdminAndShutdown(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.placed("t", 8000)
	h.placed("u", 8000, func(p *core.Profile) { p.TTL = ptrDur(0) })
	h.release(h.ready("t"))
	h.advance(301 * time.Second)
	h.mustLog("instance stopping", "profile", "t", "reason", "ttl")

	h.release(h.ready("u"))
	if err := h.c.unload("u", false); err != nil {
		t.Fatal(err)
	}
	h.mustLog("instance stopping", "profile", "u", "reason", "admin")

	h.advance(10 * time.Second) // the nodes settle
	h.release(h.ready("t"))
	h.step(evShutdown{})
	b := h.mustLog("shutdown begun")
	h.mustHaveAttrs(b, "grace", "force")
	h.mustLog("instance stopping", "profile", "t", "reason", "shutdown")
	h.mustLog("shutdown complete")
}

// The hot path stays quiet: admitting and finishing requests on a ready
// instance logs nothing at INFO or above.
func TestLog_NoInfoPerRequestOnHotPath(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 8000)
	h.release(h.ready("m"))
	n := len(h.logs.all())
	for i := 0; i < 5; i++ {
		w := h.request("m")
		h.release(h.granted(w))
	}
	for _, r := range h.logs.all()[n:] {
		if r.Level >= slog.LevelInfo {
			t.Fatalf("request path logged %v %q", r.Level, r.Msg)
		}
	}
}
