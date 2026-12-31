package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
		// a second GPU's memory is not on the device whose free figure is known
		{"the log names a second GPU too", 8000, 6000, 2000, 2000, append(log(2000), instance.DeviceMem{Name: "CUDA1", ModelMiB: 2000}), 7000, PlanQueue},
		{"the log names a second GPU too, the most that fits", 8000, 6000, 2000, 2000, append(log(2000), instance.DeviceMem{Name: "CUDA1", ModelMiB: 2000}), 5800, PlanEvict},
		{"the log names only a second GPU: the free figure decides", 8000, 6000, 2000, 2000, []instance.DeviceMem{{Name: "CUDA1", ModelMiB: 500}}, 7000, PlanEvict},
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

// The step before: the lines a real child prints reach the figure an eviction
// gives back, through the start the scheduler asks for and the real launcher.
func TestEvictionReadsTheOutputOfARealCommand(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	script := filepath.Join(t.TempDir(), "server.sh")
	if err := os.WriteFile(script, []byte(`echo "0.01.119.248 I load_tensors: CUDA0 model buffer size = 1500.00 MiB"
echo "0.01.119.250 I llama_kv_cache: CUDA0 KV buffer size = 400.00 MiB" >&2
echo "0.01.119.251 I llama_context: CUDA0 compute buffer size = 100.00 MiB"
exec sleep 60
`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := fleetHarness(t).nodes(hostNode(8000))
	h.autoStart = false
	h.command("victim", 6000).Cmd = sh + " " + script + " ${PORT}"
	w := h.request("victim")
	if len(h.starts) != 1 {
		t.Fatalf("%d starts", len(h.starts))
	}
	ports, err := instance.NewPortAllocator(21000, 21999)
	if err != nil {
		t.Fatal(err)
	}
	child, err := (&instance.ProcessLauncher{Ports: ports}).Start(h.starts[0].spec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { child.Stop(instance.StopKill); <-child.Exited() }()
	h.step(h.runStart(h.starts[0])) // the harness's own child carries the states
	h.healthy("victim")
	h.release(h.granted(w))
	h.inst("victim").child = child
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		mib, _ := h.c.reportedUse(h.inst("victim"))
		if mib == 2000 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the reading is %v, want 2000; output: %q", mib, child.Tail(10))
		}
	}
	h.nodes(hostNode(3000)) // it took 2000, another program 3000
	h.viewChanged()
	h.advance(h.c.cfg.Defaults.MinHold + time.Second)
	h.command("fits", 4800)
	h.command("big", 4801)
	if r := h.c.dryPlan("fits"); r.Action != PlanEvict {
		t.Errorf("4800 MiB: %s (%s)", r.Action, r.Reason)
	}
	if r := h.c.dryPlan("big"); r.Action != PlanQueue {
		t.Errorf("4801 MiB: %s (%s)", r.Action, r.Reason)
	}
}

// The reading of a command profile's log is for the give-back alone: no field
// of an answer, event or log line carries the reading itself. A plan that
// counts an eviction shows the sum it is part of.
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
	h.nodes(hostNode(3000))
	h.viewChanged()
	h.advance(h.c.cfg.Defaults.MinHold + time.Second)
	h.command("fits", 4000)
	h.command("big", 4900)
	fits, big := h.c.dryPlan("fits"), h.c.dryPlan("big")
	if fits.Action != PlanEvict || big.Action != PlanQueue {
		t.Fatalf("plans %s (%s), %s (%s): no eviction is counted", fits.Action, fits.Reason, big.Action, big.Reason)
	}
	shown := map[string]string{}
	for what, v := range map[string]any{"status": h.c.statusDoc(), "evicting plan": fits, "refused plan": big, "events": h.histLog, "feed": h.feedLog, "log lines": fmt.Sprintf("%+v", h.logs.all())} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		shown[what] = string(b)
		if strings.Contains(string(b), "1234") || strings.Contains(string(b), "1235") {
			t.Errorf("%s shows the reading: %s", what, b)
		}
	}
	// the sum: 3000 free + 1235 given back - 200 kept free is 4035, of 4900
	if !strings.Contains(shown["refused plan"], "short by 865 MiB") {
		t.Errorf("the refused plan does not show the sum: %s", shown["refused plan"])
	}
}
