package scheduler

import (
	"strings"
	"testing"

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
