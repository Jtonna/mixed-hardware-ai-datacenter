package scheduler

import (
	"testing"
)

// An instance's status carries how its nodes get the weights.
func TestReload_InstanceCarriesTheLoadMode(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 13000))
	h.placed("m", 3000)
	h.release(h.ready("m"))
	st := h.c.statusDoc()
	if len(st.Instances) != 1 || st.Instances[0].LoadMode != LoadModePushed {
		t.Fatalf("status %+v", st.Instances)
	}
}
