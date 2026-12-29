package scheduler

import (
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The scheduler's own machine is never NotNow (R3's scriptnotnow.go). A
// script gets it once, as fleet.local(), without NotNow, also when its view
// node is offline or has no address (a role there needs neither). Switched
// off (exclude_nodes or an operator pause: serverOff) it is not given at
// all, and not as a node to wait for either: scriptNotNowNodes skips it, so
// it is never listed twice nor named in a NotNow wait.
func TestLocalRole_SchedulerMachineNeverNotNow(t *testing.T) {
	h := localHarness(t, 20000)
	h.view.modify("host-1", func(n *core.Node) { n.Online, n.Addr = false, "" })
	h.viewChanged()
	count := func() (n int) {
		for _, f := range h.c.scriptHostNodes() {
			if f.ID != "host-1" {
				continue
			}
			n++
			if !f.Local || f.NotNow != "" {
				t.Fatalf("the scheduler's machine as %+v", f)
			}
		}
		for _, f := range h.c.scriptNotNowNodes() {
			if f.ID == "host-1" {
				t.Fatalf("listed as not now: %+v", f)
			}
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("the scheduler's machine given %d times", n)
	}
	h.scripted("s", serverShaped("a", 1000))
	if r := h.scriptReport("s"); r.Action != PlanStart || r.Host != "server" {
		t.Fatalf("%s %q: %s", r.Action, r.Host, r.Reason)
	}
	h.cfg.ExcludeNodes = []string{"host-1"}
	h.viewChanged()
	if n := count(); n != 0 {
		t.Fatalf("switched off, still given %d times", n)
	}
}
