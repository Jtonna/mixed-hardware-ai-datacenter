package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// plan() records why it evicts nothing for a queued load (evictheld.go):
// each "no eviction" path of plan, set up for real, keeps its decision
// (plan returns false, nothing is claimed, the occupant stays loaded) and
// records its rule; the queue's wait reason is today's text followed by
// "; " and the held text; the log says it once per rule and model.

// heldCase is one "no eviction" path of plan: setup leaves profile queued
// with occupant loaded and not evicted.
type heldCase struct {
	name, profile, occupant, rule string
	text                          []string // parts of the held text, in order
	setup                         func(t *testing.T) *harness
}

// holdCase: busy is idle but in its hold; m waits for its node.
func holdCase(t *testing.T) *harness {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("busy", 5000)
	h.command("m", 5000)
	h.release(h.ready("busy"))
	h.drain()
	h.request("m")
	h.drain()
	return h
}

// busyCase: busy has a request in flight and m has waited less than
// drain_after.
func busyCase(t *testing.T) (*harness, *grant) {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("busy", 5000)
	h.command("m", 5000)
	g := h.ready("busy")
	h.advance(time.Hour)
	h.drain()
	h.request("m")
	h.drain()
	return h, g
}

// noneLoadedCase: nothing of ours is loaded; m waits because something
// outside the scheduler uses the node's memory.
func noneLoadedCase(t *testing.T) *harness {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("m", 5000)
	h.view.modify("host-1", func(n *core.Node) { n.FreeMiB = 2000 })
	h.viewChanged()
	h.request("m")
	h.drain()
	return h
}

// noPlanCase: v is idle and evictable on a, busy holds b; m needs both
// nodes, so stopping v alone does not make room.
func noPlanCase(t *testing.T) *harness {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("v", 8000, onNodes("a"))
	h.placed("busy", 8000, onNodes("b"))
	h.placed("m", 20000)
	h.release(h.ready("v"))
	h.ready("busy")
	h.advance(time.Minute)
	h.request("m")
	h.drain()
	return h
}

// tightCase: the tight-fit rule refuses evicting small: with small's memory
// counted as freed, mid would keep 165 MiB, below the margin of 300.
func tightCase(t *testing.T) *harness {
	n := hostNode(7000)
	n.SharedMemory = true
	h := fleetHarness(t).nodes(n)
	reserveOn(h.cfg, 300)
	h.command("small", 3000)
	h.viewChanged()
	h.release(h.ready("small"))
	h.view.modify("host-1", func(n *core.Node) { n.FreeMiB -= 3000 })
	h.viewChanged()
	h.command("mid", 7000-200-165)
	h.advance(time.Minute)
	h.request("mid")
	h.drain()
	return h
}

var heldCases = []heldCase{
	{"hold", "m", "busy", heldNoEvictable,
		[]string{"eviction held back: no loaded model can be evicted for it now: busy is in its hold (ready 0s of 30s)"}, holdCase},
	{"busy before drain_after", "m", "busy", heldNoEvictable,
		[]string{"eviction held back: no loaded model can be evicted for it now: busy is busy (1 in flight) and the request has waited 0s of drain_after 1m0s"},
		func(t *testing.T) *harness { h, _ := busyCase(t); return h }},
	{"none loaded", "m", "", heldNoEvictable,
		[]string{"eviction held back: no loaded model to evict"}, noneLoadedCase},
	{"tight fit", "mid", "small", heldTightFit,
		[]string{"eviction held back: evicting small (idle ", ") was refused by the tight-fit rule: memory reservation: no eviction for a tight fit on a node a victim's memory is counted as freed on: node host-1 would keep 165 MiB spare after stopping small"}, tightCase},
}

func inOrder(s string, parts []string) bool {
	for _, p := range parts {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

// Every "no eviction" path: plan returns false (as before this change),
// nothing is claimed, the occupant is still loaded and ready, and the rule
// and text are recorded and shown after today's wait reason.
func TestEvictHeld_EveryPathKeepsItsDecisionAndRecordsItsRule(t *testing.T) {
	checkHeldCases(t, heldCases)
}

func checkHeldCases(t *testing.T, cases []heldCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.setup(t)
			e := h.c.entries[tc.profile]
			if e == nil {
				t.Fatalf("%s is not queued", tc.profile)
			}
			if e.claimed() {
				t.Fatalf("%s claimed %v (victims %v)", tc.profile, e.claim, e.victims)
			}
			if tc.occupant != "" {
				if in := h.c.insts[tc.occupant]; in == nil || in.state != stReady {
					t.Fatalf("%s was evicted", tc.occupant)
				}
			}
			if e.held.rule != tc.rule || !inOrder(e.held.text, tc.text) {
				t.Fatalf("held %q %q\nwant %q with %q", e.held.rule, e.held.text, tc.rule, tc.text)
			}
			wr := h.waitReasonOf(tc.profile)
			if !strings.HasSuffix(wr, "; "+e.held.text) || strings.HasPrefix(wr, heldPrefix) {
				t.Fatalf("wait reason %q: want today's text, then the held text", wr)
			}
			if got := len(h.logs.find("eviction held back", "profile", tc.profile, "rule", tc.rule)); got != 1 {
				t.Fatalf("%d log records, want 1", got)
			}
			// the decision itself, asked again on the same state
			if h.c.plan(e) {
				t.Fatal("plan returned true")
			}
			if e.claimed() || (tc.occupant != "" && h.c.insts[tc.occupant].state != stReady) {
				t.Fatal("a second plan call evicted")
			}
			// more passes: same key, no new log line
			for range 3 {
				h.c.runPasses()
			}
			if got := len(h.logs.find("eviction held back", "profile", tc.profile)); got != 1 {
				t.Fatalf("%d log records after more passes, want 1", got)
			}
		})
	}
}

// The no-plan path. A command's plan and its never-fits refusal count the
// same empty machine, so only a script profile, which may need several
// nodes, gets here: nothing is claimed, v stays loaded, and the rule and
// text are recorded, shown and logged once.
func TestEvictHeld_NoPlanKeepsItsDecisionAndRecordsItsRule(t *testing.T) {
	h := noPlanCase(t)
	check := func() {
		t.Helper()
		e := h.entry("m")
		if e.claimed() || h.inst("v").state != stReady || h.inst("busy").state != stReady {
			t.Fatalf("claim %v, v %v, busy %v", e.claim, h.inst("v").state, h.inst("busy").state)
		}
		if e.held.rule != heldNoPlan || !inOrder(e.held.text, []string{"eviction held back: the script waits: placer: need 20000 MiB (requires 20000 MiB) does not fit the available nodes"}) {
			t.Fatalf("held %q %q", e.held.rule, e.held.text)
		}
		wr := h.waitReasonOf("m")
		if !strings.HasSuffix(wr, "; "+e.held.text) || strings.HasPrefix(wr, heldPrefix) {
			t.Fatalf("wait reason %q: want today's text, then the held text", wr)
		}
		if got := len(h.logs.find("eviction held back", "profile", "m", "rule", heldNoPlan)); got != 1 {
			t.Fatalf("%d log records, want 1", got)
		}
	}
	check()
	for range 3 {
		h.c.runPasses()
	}
	check()
	h.advance(scriptReplan) // the script is asked again: the same answer
	check()
	if got := len(h.logs.find("eviction held back", "profile", "m")); got != 1 {
		t.Fatalf("%d log records in all, want 1", got)
	}
}

// The hold: once it is over, busy is evicted exactly as before, and the
// figures in the text move without a new log line.
func TestEvictHeld_HoldNamesTheIdleModel(t *testing.T) {
	h := holdCase(t)
	wr := h.waitReasonOf("m")
	if !strings.HasPrefix(wr, "placer: need 5000 MiB") ||
		!strings.Contains(wr, "; eviction held back: no loaded model can be evicted for it now: busy is in its hold (ready 0s of 30s)") {
		t.Fatalf("wait reason %q", wr)
	}
	h.advance(10 * time.Second)
	h.drain()
	if wr := h.waitReasonOf("m"); !strings.Contains(wr, "ready 10s of 30s") {
		t.Fatalf("after 10 s: %q", wr)
	}
	if n := len(h.logs.find("eviction held back", "profile", "m", "rule", heldNoEvictable)); n != 1 {
		t.Fatalf("%d log records, want 1", n)
	}
	h.advance(h.cfg.Defaults.MinHold)
	h.drain()
	if s := h.state("busy"); s == "ready" {
		t.Fatal("busy still ready after its hold")
	}
	if e := h.c.entries["m"]; e != nil && e.held.text != "" && !e.claimed() {
		t.Fatalf("a held reason is left after the eviction: %q", e.held.text)
	}
}

// Busy before drain_after: at drain_after busy becomes a draining victim
// as before, and the claimed entry shows no wait reason.
func TestEvictHeld_BusyNamesDrainAfter(t *testing.T) {
	h, g := busyCase(t)
	if wr := h.waitReasonOf("m"); !strings.Contains(wr, "busy is busy (1 in flight) and the request has waited 0s of drain_after 1m0s") {
		t.Fatalf("wait reason %q", wr)
	}
	h.advance(h.cfg.Defaults.DrainAfter + time.Second)
	h.drain()
	if s := h.state("busy"); s != "draining" {
		t.Fatalf("busy %s, want draining", s)
	}
	e := h.c.entries["m"]
	if e == nil || !e.claimed() {
		t.Fatal("m not claimed at drain_after")
	}
	if wr := h.waitReasonOf("m"); wr != "" {
		t.Fatalf("claimed entry has wait reason %q", wr)
	}
	h.release(g)
}

// The tight fit: today's text comes first, the rule and victim after it; small stays loaded.
func TestEvictHeld_TightFitNamesRuleAndVictim(t *testing.T) {
	h := tightCase(t)
	wr := h.waitReasonOf("mid")
	if !strings.HasPrefix(wr, "placer: need 6635 MiB") ||
		!strings.Contains(wr, "was refused by the tight-fit rule: memory reservation: no eviction for a tight fit") {
		t.Fatalf("wait reason %q", wr)
	}
	if h.state("small") != "ready" {
		t.Fatal("small was stopped")
	}
	for range 3 {
		h.step(evTick{})
	}
	if n := len(h.logs.find("eviction held back", "profile", "mid", "rule", heldTightFit)); n != 1 {
		t.Fatalf("%d log records, want 1", n)
	}
}

// A pass that ends before plan (here: the scheduler is shutting down)
// leaves no held reason from an earlier pass.
func TestEvictHeld_ClearedWhenAPassDoesNotReachPlan(t *testing.T) {
	h := holdCase(t)
	e := h.c.entries["m"]
	if e.held.text == "" {
		t.Fatal("no held reason to start with")
	}
	h.c.shutdown = true
	h.c.evalEntry(e)
	if e.held != (heldReason{}) {
		t.Fatalf("held %+v after a pass that did not reach plan", e.held)
	}
}
