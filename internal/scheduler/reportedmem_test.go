package scheduler

import (
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// What an eviction of a command profile gives back is what its own log says
// it took: memory another program took since is not given back, so nothing
// is evicted for a load that would not fit after it. Without such a log the
// node's free figure decides, as before.
func TestEvictionCountsWhatACommandsLogNames(t *testing.T) {
	log := []instance.DeviceMem{{Name: "CUDA0", ModelMiB: 1500, KVMiB: 400, ComputeMiB: 100},
		{Name: "RPC0[192.0.2.2:50052]", ModelMiB: 900}, {Name: "CPU", Host: true, ModelMiB: 700}}
	for _, tc := range []struct {
		name        string
		mem         []instance.DeviceMem
		other, need int
		want        PlanAction
		total       float64
	}{
		{"the log names it, another program took 1500", log, 1500, 5500, PlanQueue, 2900},
		{"the log names it, it fits after the eviction", log, 1500, 5200, PlanEvict, 2900},
		{"no such log: the free figure decides", nil, 1500, 5500, PlanEvict, 0},
		{"nothing else took memory", log, 0, 6500, PlanEvict, 2900},
	} {
		h := fleetHarness(t).nodes(hostNode(7000))
		h.command("flux", 5000)
		h.release(h.ready("flux"))
		h.children[h.inst("flux").iid].mem = tc.mem
		h.nodes(hostNode(7000 - 2000 - tc.other)) // flux took 2000
		h.viewChanged()
		h.advance(h.c.cfg.Defaults.MinHold + time.Second)
		h.command("big", tc.need)
		if r := h.c.dryPlan("big"); r.Action != tc.want {
			t.Errorf("%s: %s, want %s (%s)", tc.name, r.Action, tc.want, r.Reason)
		}
		st := h.c.instStatus(h.inst("flux"))
		if st.DeviceTotalMiB != tc.total {
			t.Errorf("%s: device total %v, want %v", tc.name, st.DeviceTotalMiB, tc.total)
		}
		if got := h.c.loadFigures(h.inst("flux"))[0]["memory_mib"]; tc.mem != nil && got != 2000.0 || tc.mem == nil && got != nil {
			t.Errorf("%s: the load's event says %v", tc.name, got)
		}
		if tc.mem != nil && (len(st.Nodes[0].Memory) != 1 || st.Nodes[0].Memory[0].TotalMiB != 2000 || len(st.Unmatched) != 1 || len(st.HostMemory) != 1) {
			t.Errorf("%s: %+v, unmatched %+v, host %+v", tc.name, st.Nodes, st.Unmatched, st.HostMemory)
		}
	}
}
