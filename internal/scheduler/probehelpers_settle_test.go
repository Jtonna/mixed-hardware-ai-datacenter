package scheduler

import (
	"context"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The end of a helper job (review M1): the job's nodes settle like after a
// projection pass. A script that names such a node gets R3's NotNow (the
// request waits), never "no node" (503). Both the request that asked for the
// probe and another profile's request waiting on the node wait, then load.
// No mechanism of R6's own does this: it is R3's scriptnotnow.go.

// settleHost is a run's host whose asynchronous probes the test answers.
type settleHost struct {
	runHost
	fn func(script.ProbeRequest) ([]byte, string, error)
}

func (h settleHost) ProbeAsync(_ context.Context, req script.ProbeRequest) ([]byte, string, error) {
	return h.fn(req)
}

// settleScript: a helper on d, measured, then the load on a (the shape of
// examples/engines/llama/r6_fit_script_test.go).
const settleScript = `
def plan(req, fleet):
    e = engine("fake")
    w = role("d", e, program = "serve", args = ["--port", PORT], name = "w")
    out = probe(e, "fit", ["--rpc", addr("w")], helpers = [w], wait = False)
    if out == None:
        fail("measuring")
    r = role("a", e, program = "serve", args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 2000), name = "serve", serves = True)
    return plan([r], api = "chat", health = "/health", keep = "on_demand", ready_timeout_s = 120)
`

func (h *harness) settleRun(ef effScriptRun, fn func(script.ProbeRequest) ([]byte, string, error)) evScriptPlanned {
	plan, err := script.Run(context.Background(), ef.src, ef.req,
		settleHost{runHost: runHost{nodes: ef.nodes, shared: testScriptHost}, fn: fn}, script.Limits{})
	return evScriptPlanned{profile: ef.profile, gen: ef.gen, plan: plan, err: err}
}

// helperJobOnD starts profile s's request, its pending probe and the helper
// job on d; the probe answers once answered is set.
func helperJobOnD(t *testing.T, h *harness, answered *bool) (*waiter, func(script.ProbeRequest) ([]byte, string, error)) {
	t.Helper()
	h.holdScripts = true
	h.scripted("s", settleScript)
	w := h.request("s")
	var asked []script.ProbeRequest
	fn := func(req script.ProbeRequest) ([]byte, string, error) {
		asked = append(asked, req)
		if *answered {
			return []byte(`{"ok": 1}`), "", nil
		}
		return nil, "starting its helpers", nil
	}
	ev := h.settleRun(h.heldScripts[0], fn)
	if ev.err != nil || len(ev.plan.Pending) != 1 {
		t.Fatalf("first run: %+v %v", ev.plan, ev.err)
	}
	h.step(ev)
	h.pending(w)
	h.step(evHelperWanted{key: "k", scope: "sc", profile: "s", req: asked[0], nodes: []core.NodeID{"d"}})
	if len(h.helperRuns) != 1 {
		t.Fatalf("not admitted: %v", h.helperHeld)
	}
	return w, fn
}

// runHeld runs every held script run from index from on, and returns how
// many there were.
func (h *harness) runHeld(from int, fn func(script.ProbeRequest) ([]byte, string, error)) int {
	n := len(h.heldScripts)
	for i := from; i < n; i++ {
		h.step(h.settleRun(h.heldScripts[i], fn))
	}
	return n - from
}

func TestHelpers_JobEndAskingRequestWaitsThenLoads(t *testing.T) {
	h, _ := scriptHarness(t)
	answered := false
	w, fn := helperJobOnD(t, h, &answered)
	answered = true
	n := len(h.heldScripts)
	h.step(evHelperProbed{job: h.helperRuns[0].job})
	if !h.c.passSettling("d") {
		t.Fatal("d does not settle after the job")
	}
	if h.runHeld(n, fn) == 0 {
		t.Fatal("no re-run after the probe")
	}
	if a, ok := h.peek(w); ok {
		t.Fatalf("answered while d settles: grant=%v err=%v", a.grant != nil, a.err)
	}
	if len(h.generics) != 0 {
		t.Fatal("a load started while d settles")
	}
	n = len(h.heldScripts)
	h.passStopSeenOn("d")
	if h.runHeld(n, fn) == 0 {
		t.Fatal("no re-run after the settle")
	}
	if len(h.generics) != 1 || h.generics[0].Node != "a" {
		t.Fatalf("the asking request did not load after the settle: %+v", h.generics)
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}

func TestHelpers_JobEndOtherProfileWaitsThenLoads(t *testing.T) {
	h, _ := scriptHarness(t)
	answered := false
	w, fn := helperJobOnD(t, h, &answered)
	h.cancel(w)
	delete(h.cfg.Profiles, "s")
	h.holdScripts = false
	h.scripted("other", scriptOn("d", "chat", 1000, 0, "on_demand"))
	wo := h.request("other")
	h.pending(wo)
	if len(h.generics) != 0 {
		t.Fatal("a load started on the helper's node")
	}
	h.step(evHelperProbed{job: h.helperRuns[0].job})
	if a, ok := h.peek(wo); ok {
		t.Fatalf("the other profile was answered when the probe ended: grant=%v err=%v", a.grant != nil, a.err)
	}
	if len(h.generics) != 0 {
		t.Fatal("a load started before d settled")
	}
	_ = fn
	h.passStopSeenOn("d")
	if len(h.generics) != 1 {
		t.Fatalf("the other profile did not load after the settle: %d", len(h.generics))
	}
	if a, ok := h.peek(wo); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}
