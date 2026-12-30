package scheduler

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Review S4: a plan that is itself pending (a probe of its run has no
// answer) is never launched, so it does not keep another profile's helpers
// off its nodes. Before, two pending profiles whose helpers sit on each
// other's planned nodes blocked each other until queue_timeout.

// crossScript: a helper on helperNode, the load on loadNode, and the plan
// returned even while the probe is pending (Plan.Pending is set).
func crossScript(helperNode, loadNode string) string {
	return `
def plan(req, fleet):
    e = engine("fake")
    w = role("` + helperNode + `", e, program = "serve", args = ["--port", PORT], name = "w")
    probe(e, "fit", ["--rpc", addr("w")], helpers = [w], wait = False)
    r = role("` + loadNode + `", e, program = "serve", args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 2000), name = "serve", serves = True)
    return plan([r], api = "chat", health = "/health", keep = "on_demand", ready_timeout_s = 120)
`
}

func TestHelpers_TwoPendingProfilesDoNotBlockEachOther(t *testing.T) {
	h, _ := scriptHarness(t)
	h.holdScripts = true
	h.scripted("pa", crossScript("d", "a"))
	h.scripted("pb", crossScript("a", "d"))
	var asked []script.ProbeRequest
	fn := func(req script.ProbeRequest) ([]byte, string, error) {
		asked = append(asked, req)
		return nil, "starting its helpers", nil
	}
	wa := h.request("pa")
	wb := h.request("pb")
	h.runHeld(0, fn)
	for _, p := range []string{"pa", "pb"} {
		e := h.c.entries[p]
		if e == nil || e.script == nil || e.script.plan == nil || len(e.script.plan.Pending) != 1 || len(e.script.plan.Roles) != 1 {
			t.Fatalf("%s does not wait with a pending plan", p)
		}
	}
	h.pending(wa)
	h.pending(wb)
	if len(asked) != 2 {
		t.Fatalf("asked %d", len(asked))
	}
	h.step(evHelperWanted{key: "ka", scope: "sa", profile: "pa", req: asked[0], nodes: []core.NodeID{"d"}})
	if len(h.helperRuns) != 1 {
		t.Fatalf("pa's helper on d was refused: %q", h.lastHeld())
	}
	// pb is refused only for the one-at-a-time rule, not for pa's plan
	h.step(evHelperWanted{key: "kb", scope: "sb", profile: "pb", req: asked[1], nodes: []core.NodeID{"a"}})
	if why := h.lastHeld(); strings.Contains(why, "planned for") {
		t.Fatalf("pb blocked by pa's pending plan: %q", why)
	}
	h.step(evHelperProbed{job: h.helperRuns[0].job})
	h.passStopSeenOn("d")
	h.step(evHelperWanted{key: "kb", scope: "sb", profile: "pb", req: asked[1], nodes: []core.NodeID{"a"}})
	if len(h.helperRuns) != 2 {
		t.Fatalf("pb's helper on a was refused after pa's job: %q", h.lastHeld())
	}
}
