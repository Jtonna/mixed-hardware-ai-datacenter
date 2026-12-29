package scheduler

import (
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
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
	h := newHarness(t)
	placeFleet(h)
	rc := &resolveCounter{scriptView: placeAgents(h)}
	h.c.view = rc
	h.viewChanged()
	p := h.llama("m", 6000)
	rc.n = 0
	h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
	if rc.n != 0 {
		t.Fatalf("copying the placement facts resolved %d names, want none", rc.n)
	}
}
