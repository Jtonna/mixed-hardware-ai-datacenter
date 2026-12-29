package scheduler

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// gateText is a closed load gate's error, as Pool.LoadGate gives it when
// the host program is another llama build.
const gateText = "the host program llama-server is llama build abc1234, but release 0.1.0 needs build a01665d30 on every member of a load"

func closeGate(h *harness) {
	h.c.loadGate = func() error { return errors.New(gateText) }
}

// wantGateRefusal checks the refusal of a closed gate: 503 same-build rule,
// the gate's text and the profile in the message, no Retry-After (only a
// restart with the right server_bin opens the gate).
func wantGateRefusal(t *testing.T, h *harness, w *waiter, profile string) {
	t.Helper()
	e := h.failed(w, http.StatusServiceUnavailable, ReasonSameBuild)
	if !strings.Contains(e.Message, gateText) || !strings.Contains(e.Message, "profile "+profile) || e.RetryAfter != 0 {
		t.Fatalf("refusal %+v", e)
	}
}

// Issue #57: with llama.cpp's projection in use, a closed gate made
// projectionWanted skip the pass and projectionRefused never refused, so
// the request waited the whole queue_timeout and its 503 said "a placement
// is available". It is refused at once now, with the gate's reason, and no
// pass or launch runs.
func TestLoadGate_ProjectionRequestRefusedAtOnce(t *testing.T) {
	h := loopTight(t)
	closeGate(h)
	w := h.request("loop")
	wantGateRefusal(t, h, w, "loop")
	if len(h.projects) != 0 || len(h.wlaunches) != 0 {
		t.Fatalf("passes %d launches %d", len(h.projects), len(h.wlaunches))
	}
	// /api/plan and the why output say the same, not "a placement is available"
	if rep := h.c.dryPlan("loop"); rep.Action != PlanReject || !strings.Contains(rep.Reason, gateText) {
		t.Fatalf("plan %+v", rep)
	}
	if r, why := h.c.waitWhy(h.cfg.Profiles["loop"]); r != ReasonSameBuild || !strings.Contains(why, gateText) {
		t.Fatalf("why %q %q", r, why)
	}
}

// Without the projection the gate refused in startInstance, as a failed
// load (502) that backed the profile off, so the next request got
// "backed off" instead of the reason. Both requests now get the gate's
// refusal, and the profile is not backed off.
func TestLoadGate_RefusalIsNotAFailedLoad(t *testing.T) {
	h := agentsHarness(t)
	closeGate(h)
	wantGateRefusal(t, h, h.request("m"), "m")
	if _, on := h.c.backoffActive("m"); on {
		t.Fatal("the profile was backed off")
	}
	wantGateRefusal(t, h, h.request("m"), "m")
	if len(h.wlaunches) != 0 {
		t.Fatalf("%d launches", len(h.wlaunches))
	}
}

// Point 1: a node that is merely not ready yet is not the gate. With the
// gate open, a request for a node held after its agent's restart waits,
// the gate is never named as the reason, and the request loads when the
// node is ready. (With the gate closed: TestLoadGate_ClosedGateWinsOverANodeNotReady.)
func TestLoadGate_ANodeNotReadyStillWaits(t *testing.T) {
	h := agentsHarness(t)
	h.c.loadGate = func() error { return nil }
	h.c.ns("a").agentHold = h.clk.Now().Add(30 * time.Second)
	w := h.request("m")
	h.pending(w)
	if r, _ := h.c.waitWhy(h.cfg.Profiles["m"]); r == ReasonSameBuild {
		t.Fatal("an open gate named as the reason")
	}
	h.advance(31 * time.Second)
	if len(h.wlaunches) != 1 {
		t.Fatalf("%d launches after the hold", len(h.wlaunches))
	}
}

// Point 2 and 4: the gate covers the launches it covered before (kind
// llama loads, in startInstance) and no others. A script profile's generic
// launch, which the gate never checked, is still placed with the gate
// closed.
func TestLoadGate_ScriptProfilesUnchanged(t *testing.T) {
	h, _ := scriptHarness(t)
	closeGate(h)
	h.scripted("s", pinnedScript)
	w := h.request("s")
	h.advance(scriptReplan)
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}

// Point 3: a loaded model keeps serving with the gate closed: its requests
// are admitted, and /api/plan says serve.
func TestLoadGate_LoadedModelStillServes(t *testing.T) {
	h := agentsHarness(t)
	h.agentReady("m")
	closeGate(h)
	w := h.request("m")
	h.granted(w)
	if rep := h.c.dryPlan("m"); rep.Action != PlanServe {
		t.Fatalf("plan %+v", rep)
	}
}

// The refusal carries the gate's own text for each of its causes (the
// texts of Pool.LoadGate and cmd/llm-scheduler hostBuildCheck) and ends
// cause-neutrally: a restart once the cause is fixed, with /api/system
// naming it. It never tells to change server_bin when that is not the
// cause.
func TestLoadGate_RefusalTextFitsEachCause(t *testing.T) {
	for name, text := range map[string]string{
		"no verified release": "Potluck serves no verified program release: programs/0.1.0: llama-server: sha256 mismatch",
		"build not readable":  "the build of the host program cannot be read, so the same-build rule cannot be checked: exec: \"llama-server\": executable file not found in $PATH",
		"another build":       gateText,
	} {
		t.Run(name, func(t *testing.T) {
			h := agentsHarness(t)
			h.c.loadGate = func() error { return errors.New(text) }
			e := h.failed(h.request("m"), http.StatusServiceUnavailable, ReasonSameBuild)
			if !strings.Contains(e.Message, text) || !strings.Contains(e.Message, "until the scheduler is restarted with that fixed") ||
				!strings.Contains(e.Message, "/api/system") || strings.Contains(e.Message, "server_bin") {
				t.Fatalf("%q", e.Message)
			}
		})
	}
}

// NIT-1: a forced profile that names an excluded node gets the same answer
// from the queue and from /api/plan when the gate is closed too: the
// exclusion, which the queue checks first.
func TestLoadGate_ExclusionFirstInQueueAndPlan(t *testing.T) {
	h := agentsHarness(t)
	closeGate(h)
	h.cfg.ExcludeNodes = []string{"b"}
	h.viewChanged()
	e := h.failed(h.request("m"), http.StatusServiceUnavailable, ReasonNodeExcluded)
	rep := h.c.dryPlan("m")
	if rep.Action != PlanReject || rep.Reason != e.Message || rep.ExcludedBy == "" {
		t.Fatalf("plan %+v, queue %q", rep, e.Message)
	}
}

// NIT-2: a profile whose instance is still there (draining after an
// unload while a request waits for it) times out with the instance's
// reason, not the gate's: the gate only stops new loads.
func TestLoadGate_WaitWhyWithAnInstanceIsNotTheGate(t *testing.T) {
	h := agentsHarness(t)
	h.agentReady("m")
	closeGate(h)
	if r, why := h.c.waitWhy(h.cfg.Profiles["m"]); r == ReasonSameBuild || strings.Contains(why, gateText) {
		t.Fatalf("why %q %q", r, why)
	}
}

// NIT-3: the gate is static, so with it closed a request is refused at
// once even when its node is merely not ready yet: waiting for the node
// cannot open the gate.
func TestLoadGate_ClosedGateWinsOverANodeNotReady(t *testing.T) {
	h := agentsHarness(t)
	closeGate(h)
	h.c.ns("a").agentHold = h.clk.Now().Add(30 * time.Second)
	wantGateRefusal(t, h, h.request("m"), "m")
}
