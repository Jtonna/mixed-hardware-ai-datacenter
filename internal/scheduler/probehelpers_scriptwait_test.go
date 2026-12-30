package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// A request whose script waits without a node has no plan, so any node its
// profile may be placed on automatically may be the one it waits for: no
// helper starts there. Its own probe is not kept off by it, nor is one by
// an entry nobody waits in, a pending plan or another error.
func TestHelpers_NoJobOnANodeAWaitingScriptMayUse(t *testing.T) {
	waits := &script.Error{Kind: script.KindNotNow, Msg: "no room now"}
	for _, tc := range []struct {
		name string
		mod  func(h *harness, e *entry)
		held bool
	}{
		{"it waits", func(*harness, *entry) {}, true},
		{"its script runs again", func(_ *harness, e *entry) { e.script.running = true }, true},
		{"the node is in no_auto_nodes", func(h *harness, _ *entry) { h.cfg.NoAutoNodes = []string{"a"} }, false},
		{"it names a node", func(_ *harness, e *entry) {
			e.script.err = &script.Error{Kind: script.KindNotNow, Node: "d", Msg: "x"}
		}, false},
		{"it failed", func(_ *harness, e *entry) { e.script.err = &script.Error{Kind: script.KindFail, Msg: "x"} }, false},
		{"its plan is pending", func(_ *harness, e *entry) {
			e.script.err, e.script.plan = nil, &script.Plan{Pending: []string{"x"}}
		}, false},
		{"its instance is still there", func(h *harness, e *entry) { h.c.insts["other"] = &inst{prof: e.prof, state: stStopping} }, false},
		{"nobody waits", func(_ *harness, e *entry) { e.waiters = nil }, false},
		{"it has not run yet", func(_ *harness, e *entry) { e.script = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := scriptHarness(t)
			h.viewChanged()
			p := h.scripted("other", scriptOn("a", "chat", 2000, 0, "on_demand"))
			e := &entry{prof: p, waiters: []*waiter{{profile: "other", reply: make(chan answer, 2)}}, script: &scriptRun{err: waits}}
			h.c.entries["other"] = e
			tc.mod(h, e)
			why := h.c.helperAdmit(helperWantedOn("k", "s1", "a"))
			if held := strings.Contains(why, "may be used by other, which waits"); held != tc.held || !held && why != "" {
				t.Fatalf("held %v (%q), want %v", held, why, tc.held)
			}
			ev := helperWantedOn("k", "s1", "a")
			ev.profile = "other"
			if why := h.c.helperAdmit(ev); why != "" {
				t.Fatalf("its own probe: %q", why)
			}
		})
	}
}

// The whole way: a request whose script asks fleet.place, gets no room and
// calls fleet.wait keeps a probe's helpers off every node it could get, so
// it loads as soon as there is room. Once it loads, the helpers start.
func TestHelpers_FleetWaitKeepsHelpersOffUntilItLoads(t *testing.T) {
	h, sv := scriptHarness(t)
	room := func(mib int) {
		h.view.modify("a", func(n *core.Node) { n.FreeMiB = mib })
		f := sv.facts["a"]
		f.MemAvailableMiB = int64(mib)
		sv.facts["a"] = f
		h.viewChanged()
	}
	room(9000)
	if why := h.c.helperAdmit(helperWantedOn("k", "s1", "a")); why != "" {
		t.Fatalf("fixture: a helper cannot go to a at all: %q", why)
	}
	h.scripted("big", `
def plan(req, fleet):
    e = engine("fake")
    p = fleet.place(13000, max_nodes = 1, evict = False)
    if not p.ok:
        fleet.wait(p.reason)
    return plan([role(p.nodes[0].node, e, program = "serve", args = ["--port", PORT], name = "serve")], api = "chat", ready_timeout_s = 120)
`)
	w := h.request("big")
	h.pending(w)
	refused := func() {
		t.Helper()
		for _, id := range []core.NodeID{"a", "d"} {
			h.step(helperWantedOn("k", "s1", id))
			if len(h.helperRuns) != 0 || !strings.Contains(h.lastHeld(), "may be used by big, which waits") {
				t.Fatalf("%s: %d jobs, held %q", id, len(h.helperRuns), h.lastHeld())
			}
		}
	}
	refused()
	// also after the script has run again and still waits
	h.advance(scriptReplan + time.Second)
	h.pending(w)
	refused()
	room(15000)
	h.advance(scriptReplan)
	h.viewChanged()
	if len(h.generics) != 1 || h.lastGeneric().Node != "a" {
		t.Fatalf("%d launches, want one on a once it has room", len(h.generics))
	}
	h.healthy("big")
	h.granted(w)
	h.step(helperWantedOn("k", "s1", "d"))
	if len(h.helperRuns) != 1 {
		t.Fatalf("no helper on d after the load: %q", h.lastHeld())
	}
}
