package scheduler

import (
	"testing"
	"time"
)

// Waiting requests for script profiles are served in the order they came,
// also when a hold ends between two runs of their scripts (see #117).

// askPlace serves on the node fleet.place gives, and waits when it gives none.
const askPlace = `
def plan(req, fleet):
    p = fleet.place(13000, max_nodes = 1)
    if not p.ok:
        fleet.wait(p.reason)
    return plan([role(p.nodes[0].node, engine("fake"), program = "serve", args = ["--port", PORT], name = "serve", needs = mem(device_mib = 13000))], api = "chat")
`

// overtakeFleet has "busy" ready and idle on "a", still in its hold, and two
// script profiles that only fit there: "old" (askPlace) and "young".
func overtakeFleet(t *testing.T, young string) (h *harness, hold time.Duration) {
	t.Helper()
	h, _ = scriptHarness(t)
	h.scripted("busy", scriptOn("a", "chat", 13000, 0, "on_demand")).TTL = ptrDur(0)
	h.scripted("old", askPlace)
	h.scripted("young", young)
	h.viewChanged()
	h.release(h.ready("busy"))
	return h, h.c.hold(h.inst("busy"))
}

func TestScriptQueue_OlderRequestGoesFirstWhenAHoldEnds(t *testing.T) {
	for _, tc := range []struct{ name, young string }{
		{"the younger names the node", scriptOn("a", "chat", 13000, 0, "on_demand")},
		{"both ask for a place", askPlace},
	} {
		for _, gap := range []time.Duration{2 * time.Second, 3 * time.Second, 4 * time.Second} {
			t.Run(tc.name+", "+gap.String()+" later", func(t *testing.T) {
				h, hold := overtakeFleet(t, tc.young)
				h.advance(hold - 6*time.Second)
				old := h.request("old") // its script answers "wait" now
				h.pending(old)
				h.advance(gap)
				young := h.request("young")
				h.pending(young)
				for range 12 { // the hold ends and every script has run again; nodes report all the while
					h.advance(time.Second)
					h.viewChanged()
				}
				if n := len(h.generics); n != 2 {
					t.Fatalf("%d launches, want busy's and one more", n)
				}
				if got := h.lastGeneric().Profile; got != "old" {
					t.Fatalf("%s starts first, want the older request", got)
				}
				h.healthy("old")
				h.granted(old)
				h.pending(young)
			})
		}
	}
}

// An older request that still cannot start does not keep a younger one back.
func TestScriptQueue_YoungerGoesWhenTheOlderStillWaits(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("old", `
def plan(req, fleet):
    fleet.wait("not yet")
`)
	h.scripted("young", scriptOn("a", "chat", 4000, 0, "on_demand"))
	h.viewChanged()
	old := h.request("old")
	h.advance(2 * time.Second)
	runs := h.scriptRuns
	young := h.request("young")
	h.healthy("young")
	h.granted(young)
	h.pending(old)
	if got := h.scriptRuns - runs; got != 2 {
		t.Fatalf("%d script runs, want young's and one more of old's", got)
	}
}

// Two older requests are each asked once. Their scripts end at different
// times, and the one that ended first is not asked again for the other.
func TestScriptQueue_EachOlderRequestIsAskedOnce(t *testing.T) {
	h, _ := scriptHarness(t)
	for _, name := range []string{"old-1", "old-2"} {
		h.scripted(name, "\ndef plan(req, fleet):\n    fleet.wait(\"not yet\")\n")
	}
	h.scripted("young", scriptOn("a", "chat", 4000, 0, "on_demand"))
	h.viewChanged()
	h.request("old-1")
	h.request("old-2")
	h.advance(time.Second)
	h.holdScripts = true // from here each run ends when the test says so
	runs := h.scriptRuns
	young := h.request("young")
	h.step(h.runScript(h.heldScripts[0]))
	if len(h.heldScripts) != 3 || h.heldScripts[1].profile != "old-1" || h.heldScripts[2].profile != "old-2" {
		t.Fatalf("held runs %d, want young's and one of each older request", len(h.heldScripts))
	}
	for _, ef := range h.heldScripts[1:3] {
		h.pending(young)
		h.advance(time.Second)
		h.step(h.runScript(ef))
	}
	if len(h.generics) != 1 || h.lastGeneric().Profile != "young" {
		t.Fatalf("%d launches, want young's once both have answered", len(h.generics))
	}
	if got := h.scriptRuns - runs; got != 3 {
		t.Fatalf("%d script runs, want 3", got)
	}
}

// The order holds for every hold that ends, not just the first: a request
// that had its chance once and went back to waiting asks the older ones again.
func TestScriptQueue_OrderHoldsAtTheNextHoldToo(t *testing.T) {
	for shift := range 6 {
		t.Run((time.Duration(shift) * time.Second).String(), func(t *testing.T) {
			h, hold := overtakeFleet(t, askPlace)
			h.scripted("old-2", askPlace)
			tick := func(n int) {
				for range n {
					h.advance(time.Second)
					h.viewChanged()
				}
			}
			h.advance(hold - 6*time.Second)
			old := h.request("old")
			h.advance(time.Second)
			old2 := h.request("old-2")
			h.advance(time.Second)
			young := h.request("young")
			tick(12)
			h.healthy("old")
			l := h.granted(old)

			// young's next run takes 2 s, so it and old-2 no longer run together
			h.holdScripts = true
			for i := 0; i < 10 && len(h.heldScripts) < 2; i++ {
				h.advance(time.Second)
			}
			if len(h.heldScripts) != 2 {
				t.Fatalf("held runs %d, want old-2's and young's", len(h.heldScripts))
			}
			for _, name := range []string{"old-2", "young"} {
				for _, ef := range h.heldScripts {
					if ef.profile == name {
						h.step(h.runScript(ef))
					}
				}
				h.advance(2 * time.Second)
			}
			h.holdScripts, h.heldScripts = false, nil

			tick(shift)
			h.release(l)
			tick(int(h.c.hold(h.inst("old"))/time.Second) + 12)
			if got := h.lastGeneric().Profile; got != "old-2" {
				t.Fatalf("%s starts next, want old-2", got)
			}
			h.healthy("old-2")
			h.granted(old2)
			h.pending(young)
		})
	}
}
