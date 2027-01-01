package scheduler

import (
	"fmt"
	"log/slog"
	"slices"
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

// mustStep is the profile's first line of a load step (steps.go).
func (h *harness) mustStep(profile, step string, match ...any) logRec {
	h.t.Helper()
	return h.mustLog(LoadStepMsg, append([]any{"profile", profile, "step", step}, match...)...)
}

// wantSteps checks the profile's step lines: exactly want, in order, all with
// one instance_key.
func (h *harness) wantSteps(profile string, want ...string) {
	h.t.Helper()
	var got []string
	keys := map[any]bool{}
	for _, r := range h.logs.find(LoadStepMsg, "profile", profile) {
		got = append(got, r.Attrs["step"].(string))
		keys[r.Attrs["instance_key"]] = true
	}
	if !slices.Equal(got, want) {
		h.t.Fatalf("steps of %s: %v, want %v", profile, got, want)
	}
	if len(keys) != 1 || keys[""] {
		h.t.Fatalf("keys of %s: %v, want one", profile, keys)
	}
}

func TestLog_StartupSequenceOfAScript(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	w := &waiter{profile: "m", alias: true, reply: make(chan answer, 2)}
	h.step(evAcquire{w: w})
	h.healthy("m")
	h.granted(w)

	if e := h.mustStep("m", StepQueued); e.Level != slog.LevelInfo {
		t.Errorf("level %v", e.Level)
	}
	h.mustHaveAttrs(h.mustStep("m", StepPlaced), "nodes")
	h.mustHaveAttrs(h.mustStep("m", StepReady), "took_s", "since_queued_s", "need_mib")
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepServerStarted, StepReady)
}

func TestLog_EvictionClaimStopAndStopped(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m1", 12000)
	h.placed("m2", 12000)
	g := h.ready("m1")
	h.release(g)
	h.request("m2")
	h.advance(61 * time.Second)

	cl := h.mustStep("m2", StepEvicting)
	h.mustHaveAttrs(cl, "nodes", "victims")
	if got := cl.Attrs["victims"]; !strings.Contains(strings.Join(toStrings(got), ","), "m1") {
		t.Errorf("victims = %v", got)
	}
	h.mustStep("m1", StepStopping, "why", "evicted", "evicted_for", "m2", "evicted_for_key", cl.Attrs["instance_key"])
	st := h.mustStep("m1", StepUnloaded, "requests_served", 1, "why", "evicted", "outcome", StepOK)
	h.mustHaveAttrs(st, "loaded_s")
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
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.request("m")
	h.exit("m", 1)
	lf := h.mustStep("m", StepFailed, "phase", "loading", "node_id", "a")
	if lf.Level != slog.LevelError {
		t.Errorf("level %v, want ERROR", lf.Level)
	}
	if !strings.Contains(lf.Attrs["exit_reason"].(string), "exit code 1") || !strings.Contains(lf.Attrs["reason"].(string), "the server exited: exit code 1") {
		t.Errorf("attrs %v", lf.Attrs)
	}
	for _, r := range h.logs.all() {
		if strings.Contains(fmt.Sprint(r.Attrs), "out of memory") {
			t.Errorf("a line holds the engine's output: %s %v", r.Msg, r.Attrs)
		}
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
	h.mustStep("m", StepReturned, "outcome", StepFail, "reason", ReasonAgentUnreachable, "node_id", "b")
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
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.cfg.Defaults.ForcedNodeGrace = time.Hour // keep the fail-fast out of this test
	h.placed("f", 8000, onNodes("ghost"))
	h.knownAbsent(KnownAbsentNode{ID: "ghost"})
	h.viewChanged()
	h.request("f")
	h.advance(601 * time.Second)
	qt := h.mustStep("f", StepDropped, "outcome", StepRefused, "reason", "queue_timeout: cluster busy")
	if qt.Level != slog.LevelWarn {
		t.Errorf("level %v", qt.Level)
	}
	h.mustHaveAttrs(qt, "took_s")
}

func TestLog_NodeLossIsError(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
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
	h.mustStep("m", StepStopping, "why", "node_loss")
}

func TestLog_StopReasonsTTLAdminAndShutdown(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("t", 8000)
	h.placed("u", 8000, func(p *core.Profile) { p.TTL = ptrDur(0) })
	h.release(h.ready("t"))
	h.advance(301 * time.Second)
	h.mustStep("t", StepStopping, "why", "idle")

	h.release(h.ready("u"))
	if err := h.c.unload("u", false); err != nil {
		t.Fatal(err)
	}
	h.mustStep("u", StepStopping, "why", "api")

	h.advance(10 * time.Second) // the nodes settle
	h.release(h.ready("t"))
	h.step(evShutdown{})
	b := h.mustLog("shutdown begun")
	h.mustHaveAttrs(b, "grace", "force")
	h.mustStep("t", StepStopping, "why", "shutdown")
	h.mustLog("shutdown complete")
}

// The hot path stays quiet: admitting and finishing requests on a ready
// instance logs nothing at INFO or above.
func TestLog_NoInfoPerRequestOnHotPath(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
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
