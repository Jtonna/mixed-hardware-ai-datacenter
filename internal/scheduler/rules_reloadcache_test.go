package scheduler

import (
	"testing"
)

func TestParseMemTotal(t *testing.T) {
	if got := parseMemTotalMiB("MemFree:  100 kB\nMemTotal:       32768000 kB\n"); got != 32000 {
		t.Fatalf("got %d", got)
	}
	if got := parseMemTotalMiB("nothing here"); got != 0 {
		t.Fatalf("got %d", got)
	}
}

// An instance's status carries how its nodes get the weights.
func TestReload_InstanceCarriesTheLoadMode(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 13000))
	h.placed("m", 3000)
	h.release(h.ready("m"))
	st := h.c.statusDoc()
	if len(st.Instances) != 1 || st.Instances[0].LoadMode != LoadModePushed {
		t.Fatalf("status %+v", st.Instances)
	}
}
