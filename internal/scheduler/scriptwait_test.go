package scheduler

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// placeCall is the fleet.place call that says req.
func placeCall(req script.PlaceRequest) string {
	args := []string{fmt.Sprint(req.NeedMiB), fmt.Sprintf("evict = %v", map[bool]string{true: "True", false: "False"}[req.Evict])}
	if len(req.Nodes) > 0 {
		args = append(args, fmt.Sprintf("nodes = %q", req.Nodes))
	}
	if req.MaxNodes > 0 {
		args = append(args, fmt.Sprintf("max_nodes = %d", req.MaxNodes))
	}
	if req.ReserveMiB > 0 {
		args = append(args, fmt.Sprintf("reserve_mib = %d", req.ReserveMiB))
	}
	if req.MinShareMiB > 0 {
		args = append(args, fmt.Sprintf("min_share_mib = %d", req.MinShareMiB))
	}
	if len(req.Tiers) > 0 {
		args = append(args, fmt.Sprintf("tiers = %q", req.Tiers))
	}
	if req.PreferLastLoaded != "" {
		args = append(args, fmt.Sprintf("prefer_last_loaded = %q", req.PreferLastLoaded))
	}
	return strings.ReplaceAll(strings.Join(args, ", "), `" "`, `", "`)
}

// placedScript places with call and runs one role per placed node; no_fit
// and forced_unavailable wait (memory or a forced node may come back),
// exceeds_capacity and invalid fail: what a library twin of a Go-placed
// profile does.
func placedScript(call string) string {
	return `
def plan(req, fleet):
    e = engine("fake")
    p = fleet.place(` + call + `)
    if not p.ok:
        if p.reason in ("no_fit", "forced_unavailable"):
            fleet.wait(p.message)
        fail(p.reason + ": " + p.message)
    roles = []
    for i, n in enumerate(p.nodes):
        roles.append(role(n.node, e, program = "serve", args = ["--port", PORT], needs = mem(device_mib = 1), name = "r%d" % i, serves = i == 0))
    return plan(roles, api = "chat")
`
}

// The action a plan check reports for a script that places with fleet.place
// and waits on no_fit, on idle and busy fleets: start, evict, queue (wait)
// or reject. The expected lines are the actions built-in profiles of the
// same needs got (testdata/fleetplace_actions.txt).
func TestScriptWaitActions(t *testing.T) {
	old := func(h *harness, name, node string) *grant {
		h.placed(name, 9000, onNodes(node))
		return h.ready(name)
	}
	fleets := []struct {
		name string
		set  func(h *harness)
	}{
		{"idle", func(*harness) {}},
		{"busy-b", func(h *harness) { old(h, "old", "b") }}, // in flight: never evicted
		{"held-b", func(h *harness) { h.release(old(h, "old", "b")) }},
		{"evictable-b", func(h *harness) { h.release(old(h, "old", "b")); h.advance(time.Minute) }},
		{"busy-b-and-a", func(h *harness) { old(h, "old", "b"); old(h, "old2", "a") }},
	}
	// Not compared: the built-in path held the first to per-node projected
	// rows, and refused a named node absent from the view for a minute (a
	// script's facts do not say how long a node has been absent).
	skip := map[string]bool{"evicts": true, "evictable-b/forced-missing": true}
	var got []string
	for _, f := range fleets {
		for _, evict := range []bool{false, true} {
			h := fleetHarness(t)
			placeFleet(h)
			h.viewChanged()
			f.set(h)
			cases := append(placeSettings[0].cases(evict), placeCase{"on-b", script.PlaceRequest{NeedMiB: 9000, Evict: evict, MinShareMiB: placeSettings[0].minShare, Nodes: []string{"b"}}})
			for _, c := range cases {
				if skip[c.name] || skip[f.name+"/"+c.name] || !evict && len(c.req.Nodes) > 0 {
					continue
				}
				r := h.planOf(h.scripted("twin-"+c.name, placedScript(placeCall(c.req))))
				got = append(got, fmt.Sprintf("%s | evict %v | %s: %s", f.name, evict, c.name, r.Action))
			}
		}
	}
	if len(got) != 99 {
		t.Fatalf("%d cases, want 99", len(got))
	}
	wantLines(t, "fleetplace_actions.txt", got)
}

// A script that waits keeps its request queued (no 503), is held with its
// words, runs again after scriptReplan, and starts once the fleet has room;
// queue_timeout still answers it.
func TestScriptWaitQueuesThenStarts(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", `
def plan(req, fleet):
    e = engine("fake")
    p = fleet.place(13000, max_nodes = 1, evict = False)
    if not p.ok:
        fleet.wait(p.reason)
    return plan([role(p.nodes[0].node, e, program = "serve", args = ["--port", PORT], name = "serve")], api = "chat", ready_timeout_s = 120)
`)
	h.viewChanged()
	a := h.viewNode("a")
	full := a
	a.FreeMiB = 9000 // a has no room for 13000 now
	h.view.set(a, h.viewNode("d"))
	f := sv.facts["a"]
	f.MemAvailableMiB = 9000
	sv.facts["a"] = f
	h.viewChanged()
	if n, _ := h.c.node("a"); h.c.liveBudget("a", n) != 8000 {
		t.Fatalf("fixture: a's live budget %d, want 8000", h.c.liveBudget("a", n))
	}
	w := h.request("s")
	h.pending(w) // not answered: no 503
	if e := h.c.entries["s"]; e == nil || !strings.Contains(e.held.text, "the script waits: no_fit") {
		t.Fatalf("entry %+v: want it held by the script's wait", e)
	}
	if len(h.generics) != 0 {
		t.Fatal("launched while waiting")
	}
	// room comes back: after scriptReplan the script runs again and starts
	h.view.set(full, h.viewNode("d"))
	f.MemAvailableMiB = 15000
	sv.facts["a"] = f
	h.advance(scriptReplan)
	h.viewChanged()
	if len(h.generics) != 1 || h.lastGeneric().Node != "a" {
		t.Fatalf("launches %d, want one on a once it has room", len(h.generics))
	}
}

// fleet.place with nodes= naming a node that takes no new load now ends
// the run as naming it does (R3's not_now): a paused node is refused at
// arrival, as kind llama refuses a paused forced node; an offline one
// waits.
func TestFleetPlaceForcedNotNowIsTheNotNowPath(t *testing.T) {
	src := `
def plan(req, fleet):
    p = fleet.place(1000, nodes = ["d"])
    if not p.ok:
        fleet.wait(p.message)
    return plan([role(p.nodes[0].node, engine("fake"), program = "serve", args = ["--port", PORT], name = "serve")], api = "chat")
`
	t.Run("paused", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.view.modify("d", func(n *core.Node) { n.Paused = true })
		h.viewChanged()
		h.scripted("s", src)
		e := h.failed(h.request("s"), http.StatusServiceUnavailable, ReasonForcedUnavailable)
		if !strings.Contains(e.Message, "node d, which takes no new load: paused by an operator") {
			t.Fatal(e.Message)
		}
	})
	t.Run("offline", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.view.modify("d", func(n *core.Node) { n.Online = false })
		h.viewChanged()
		h.scripted("s", src)
		w := h.request("s")
		notNowWaits(t, h, w, "offline")
	})
}
