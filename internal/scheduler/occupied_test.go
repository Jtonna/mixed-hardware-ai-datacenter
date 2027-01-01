package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// The owner's counter: every time a request's only option was a console
// another instance holds, one occupiedOnly event when the case ends, with
// how it ended. Observation only: nothing it does changes a decision.

// occupiedHarness has the scheduler's own node held by the command profile
// "small" (loaded, ready, idle, younger than min_hold) and a command
// profile "m" that only that node can take.
func occupiedHarness(t *testing.T) (*harness, *grant) {
	t.Helper()
	h := fleetHarness(t).nodes(hostNode(7000), smallNode("b", 4, 3000))
	h.command("small", 2000)
	h.command("m", 6000)
	h.viewChanged()
	g := h.ready("small")
	h.view.modify("host-1", func(n *core.Node) { n.FreeMiB -= 2000 })
	h.viewChanged()
	return h, g
}

func occupiedEvents(h *harness) []history.Event { return h.of(history.TOccupiedOnly) }

func oneOccupied(t *testing.T, h *harness, outcome string) history.Event {
	t.Helper()
	ev := occupiedEvents(h)
	if len(ev) != 1 {
		t.Fatalf("%d occupiedOnly events, want 1: %+v", len(ev), ev)
	}
	e := ev[0]
	if e.Profile != "m" || e.Severity != history.Info || e.Data["outcome"] != outcome ||
		fmt.Sprint(e.Data["occupied_nodes"]) != "[host-1]" || fmt.Sprint(e.Data["occupants"]) != "[small]" {
		t.Fatalf("event %+v, want m on host-1 held by small, outcome %s", e, outcome)
	}
	if _, ok := e.Data["began"].(int64); !ok {
		t.Fatalf("began %T %v", e.Data["began"], e.Data["began"])
	}
	return e
}

func TestOccupiedOnly_CommandWaitedForTheOccupantToLeave(t *testing.T) {
	h, g := occupiedHarness(t)
	h.release(g)
	w := h.request("m")
	if h.c.insts["m"] != nil {
		t.Fatalf("m started while small holds the node")
	}
	for range 3 { // many passes, one case
		h.advance(time.Second)
		h.viewChanged()
	}
	if len(occupiedEvents(h)) != 0 {
		t.Fatalf("an event before the case ended")
	}
	h.step(evUnload{profile: "small"}) // the occupant leaves by itself
	h.advance(5 * time.Second)
	h.view.modify("host-1", func(n *core.Node) { n.FreeMiB = 7000 })
	h.viewChanged()
	h.advance(time.Second)
	if h.c.insts["m"] == nil {
		t.Fatalf("m did not start after small left")
	}
	e := oneOccupied(t, h, "waited")
	if ws, _ := e.Data["wait_s"].(float64); ws < 3 {
		t.Fatalf("wait_s %v", e.Data["wait_s"])
	}
	if _, ok := e.Data["evicted"]; ok {
		t.Fatalf("evicted set without an eviction")
	}
	_ = w
}

func TestOccupiedOnly_CommandStartedAfterAnEviction(t *testing.T) {
	h, g := occupiedHarness(t)
	h.release(g)
	h.request("m")
	h.advance(31 * time.Second) // small passes min_hold: it is evicted
	h.viewChanged()
	for range 4 {
		h.advance(2 * time.Second)
		h.view.modify("host-1", func(n *core.Node) { n.FreeMiB = 7000 })
		h.viewChanged()
	}
	if h.c.insts["m"] == nil {
		t.Fatalf("m did not start after the eviction")
	}
	e := oneOccupied(t, h, "evicted")
	ev, _ := e.Data["evicted"].([]map[string]any)
	if len(ev) != 1 || ev[0]["profile"] != "small" || ev[0]["busy"] != false {
		t.Fatalf("evicted %#v", e.Data["evicted"])
	}
	if idle, _ := ev[0]["idle_s"].(float64); idle < 30 {
		t.Fatalf("idle_s %v", ev[0]["idle_s"])
	}
}

func TestOccupiedOnly_CommandTimedOut(t *testing.T) {
	h, _ := occupiedHarness(t)
	h.c.cfg.Defaults.QueueTimeout = 20 * time.Second // before small passes min_hold (30 s): nothing evicts it
	w := h.request("m")
	h.advance(21 * time.Second)
	h.viewChanged()
	if a, ok := h.peek(w); !ok || a.err == nil {
		t.Fatalf("m was not refused at queue_timeout")
	}
	e := oneOccupied(t, h, "timed_out")
	if e.Data["how"] != "queue_timeout" {
		t.Fatalf("how %v", e.Data["how"])
	}
	if ws, _ := e.Data["wait_s"].(float64); ws < 20 {
		t.Fatalf("wait_s %v", e.Data["wait_s"])
	}
}

func TestOccupiedOnly_CommandCancelled(t *testing.T) {
	h, _ := occupiedHarness(t)
	w := h.request("m")
	h.advance(5 * time.Second)
	h.cancel(w)
	oneOccupied(t, h, "cancelled")
}

// Not counted: a request that starts at once, and one that waits for a
// reason other than an occupied console.
func TestOccupiedOnly_CommandNotCountedOtherwise(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("m", 6000)
	h.viewChanged()
	h.release(h.ready("m"))
	if n := len(occupiedEvents(h)); n != 0 {
		t.Fatalf("%d events for a request that started at once", n)
	}
	h = fleetHarness(t).nodes(hostNode(5000))
	h.command("big", 6000)
	h.viewChanged()
	w := h.request("big") // too big for any node: nothing of ours is in the way
	h.advance(5 * time.Second)
	h.cancel(w)
	if n := len(occupiedEvents(h)); n != 0 {
		t.Fatalf("%d events for a request no occupant was in the way of", n)
	}
}
