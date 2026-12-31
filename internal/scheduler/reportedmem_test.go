package scheduler

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// What an eviction of a command profile gives back is what its own log says
// it took, at most needs_mib: memory another program took since is not given
// back, so nothing is evicted for a load that would not fit after it. Without
// such a log the node's free figure decides, and needs_mib is the most that
// counts.
func TestEvictionCountsWhatACommandsLogNames(t *testing.T) {
	log := func(mib float64) []instance.DeviceMem {
		return []instance.DeviceMem{{Name: "CUDA0", ModelMiB: mib - 500, KVMiB: 400, ComputeMiB: 100},
			{Name: "RPC0[192.0.2.2:50052]", ModelMiB: 900}, {Name: "CPU", Host: true, ModelMiB: 700}}
	}
	for _, tc := range []struct {
		name                     string
		free, needs, took, other int // free before the load, the victim's needs_mib, what it took, what another program took since
		mem                      []instance.DeviceMem
		need                     int // of the new request
		want                     PlanAction
	}{
		// the review's example: 8000 in all, 3000 free now, 2000 come back
		{"another program took 3000", 8000, 6000, 2000, 3000, log(2000), 7000, PlanQueue},
		{"another program took 3000, the most that fits after the eviction", 8000, 6000, 2000, 3000, log(2000), 4800, PlanEvict},
		{"another program took 3000, one more", 8000, 6000, 2000, 3000, log(2000), 4801, PlanQueue},
		{"no such log: the free figure decides", 8000, 6000, 2000, 3000, nil, 7000, PlanEvict},
		{"the log names more than needs_mib", 8000, 2500, 5000, 0, log(5000), 5300, PlanEvict},
		{"the log names more than needs_mib, one more", 8000, 2500, 5000, 0, log(5000), 5301, PlanQueue},
		{"nothing else took memory", 7000, 5000, 2000, 0, log(2000), 6500, PlanEvict},
	} {
		h := fleetHarness(t).nodes(hostNode(tc.free))
		h.command("victim", tc.needs)
		h.release(h.ready("victim"))
		h.children[h.inst("victim").iid].mem = tc.mem
		h.nodes(hostNode(tc.free - tc.took - tc.other))
		h.viewChanged()
		h.advance(h.c.cfg.Defaults.MinHold + time.Second)
		h.command("big", tc.need)
		if r := h.c.dryPlan("big"); r.Action != tc.want {
			t.Errorf("%s: %s, want %s (%s)", tc.name, r.Action, tc.want, r.Reason)
		}
	}
}

// The reading of a command profile's log is for the give-back alone: no
// answer, event or log line shows it.
func TestACommandsLogReadingIsNotShown(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(8000))
	h.command("flux", 5000)
	w := h.request("flux")
	h.children[h.inst("flux").iid].mem = []instance.DeviceMem{{Name: "CUDA0", ModelMiB: 1234.5}, {Name: "CPU", Host: true, ModelMiB: 1234.5}}
	h.healthy("flux")
	h.release(h.granted(w))
	if mib, ok := h.c.reportedUse(h.inst("flux")); !ok || mib != 1234.5 {
		t.Fatalf("the reading is %v %v: the test shows nothing", mib, ok)
	}
	h.viewChanged()
	h.command("big", 7000)
	for what, v := range map[string]any{"status": h.c.statusDoc(), "plan": h.c.dryPlan("big"), "events": h.histLog, "feed": h.feedLog, "log lines": fmt.Sprintf("%+v", h.logs.all())} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if strings.Contains(string(b), "1234") || strings.Contains(string(b), "1235") {
			t.Errorf("%s shows the reading: %s", what, b)
		}
	}
}
