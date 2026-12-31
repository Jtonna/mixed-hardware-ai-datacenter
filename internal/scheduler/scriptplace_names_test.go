package scheduler

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// resolveCounter counts the view's name lookups (the fleet view logs an
// ambiguous hostname at Error level when it resolves one).
type resolveCounter struct {
	*scriptView
	n int
}

func (v *resolveCounter) Resolve(name string) (core.NodeID, error) {
	v.n++
	return v.scriptView.Resolve(name)
}

// A script run copies its placement facts without asking the view to
// resolve any name: a script that never calls fleet.place leaves the view
// (and its ambiguous-hostname log) as main does.
func TestFleetPlaceFactsResolveNoName(t *testing.T) {
	h := fleetHarness(t)
	placeFleet(h)
	rc := &resolveCounter{scriptView: placeAgents(h)}
	h.c.view = rc
	h.viewChanged()
	p := h.placed("m", 6000)
	rc.n = 0
	h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
	if rc.n != 0 {
		t.Fatalf("copying the placement facts resolved %d names, want none", rc.n)
	}
}

// fleet.place answers a forced name the script cannot see as it answers a
// name no node has: the scheduler's machine, an excluded node and an
// unknown name, listed twice, get the same answer with no id in it.
func TestFleetPlaceForcedNamesOnlyAmongSeenNodes(t *testing.T) {
	h := fleetHarness(t)
	h.nodes(hostNode(7800), laptop("d", 7000), laptop("x", 7000))
	h.cfg.ExcludeNodes = []string{"x"}
	placeAgents(h)
	h.viewChanged()
	p := h.placed("m", 4000)
	answer := func(name string) string {
		got, err := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes()).place(script.PlaceRequest{NeedMiB: 4000, Nodes: []string{name, name}})
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(got.Reason)+": "+got.Message+" missing "+strings.Join(got.Missing, ","), name, "<name>")
	}
	unknown := answer("nowhere")
	for _, name := range []string{"host-1", "x"} {
		if got := answer(name); got != unknown {
			t.Errorf("forced %s twice: %q, an unknown name: %q", name, got, unknown)
		}
	}
	for _, id := range []string{"host-1", "x"} {
		if strings.Contains(unknown, id) {
			t.Errorf("the answer names %s: %q", id, unknown)
		}
	}
}
