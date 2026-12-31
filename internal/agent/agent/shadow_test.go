package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/devices"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/hw"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

type logLines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// shadow returns the comparison's lines.
func (l *logLines) shadow() (out []map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range strings.Split(l.b.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == shadowMsg {
			out = append(out, m)
		}
	}
	return out
}

func sysDev(name string, total, free int64, shares bool, vendor string) hw.SystemDevice {
	return hw.SystemDevice{Vendor: vendor, Model: vendor + " card", PCI: "0000:01:00.0", Figure: hw.FigureDRM,
		Device: agentproto.Device{Name: name, Backend: "vulkan", TotalMiB: total, FreeMiB: free, SharesSystemMemory: shares}}
}

func TestCompareDevices(t *testing.T) {
	printed := devices.Parse("Available devices:\n  Vulkan0: NVIDIA GeForce (8000 MiB, 7900 MiB free)\n  Vulkan1: AMD Radeon (14947 MiB, 14900 MiB free)\n")
	old := []agentproto.Device{{Name: "Vulkan0", TotalMiB: 8000, FreeMiB: 7900}, {Name: "Vulkan1", TotalMiB: 14947, FreeMiB: 14900, SharesSystemMemory: true}}
	n, a := sysDev("Vulkan0", 8000, 7990, false, "nvidia"), sysDev("Vulkan1", 14947, 14900, true, "amd")
	for _, tc := range []struct {
		name string
		old  []agentproto.Device
		list []hw.SystemDevice
		want string // result:differs per line
	}{
		{"equal, free memory apart", old, []hw.SystemDevice{n, a}, "equal: equal:"},
		{"another order", old, []hw.SystemDevice{sysDev("Vulkan0", 14947, 14900, true, "amd"), sysDev("Vulkan1", 8000, 7990, false, "nvidia")},
			"different:card,total,integrated different:card,total,integrated"},
		{"another order of cards of one size", old[:1], []hw.SystemDevice{sysDev("Vulkan0", 8000, 7900, false, "amd")}, "different:card"},
		{"one MiB apart", old[:1], []hw.SystemDevice{sysDev("Vulkan0", 8001, 7900, false, "nvidia")}, "different:total"},
		{"another name", old[:1], []hw.SystemDevice{sysDev("CUDA0", 8000, 7900, false, "nvidia")}, "different:name"},
		{"another integrated flag", old[:1], []hw.SystemDevice{sysDev("Vulkan0", 8000, 7900, true, "nvidia")}, "different:integrated"},
		{"two cards alike", []agentproto.Device{old[0], {Name: "Vulkan1", TotalMiB: 8000}},
			[]hw.SystemDevice{n, sysDev("Vulkan1", 8000, 7990, false, "nvidia")}, "equal_unordered: different:card"},
		{"no total", old[:1], []hw.SystemDevice{sysDev("Vulkan0", hw.Unknown, hw.Unknown, false, "nvidia")}, "no_figure:"},
		{"only in the engine's list", old, []hw.SystemDevice{n}, "equal: only_old:"},
		{"only in the system's list", old[:1], []hw.SystemDevice{n, a}, "equal: only_new:"},
		{"none in either", nil, nil, "equal:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for i, row := range compareDevices(tc.old, printed[:len(tc.old)], tc.list) {
				m := map[string]any{}
				for j := 0; j < len(row); j += 2 {
					m[row[j].(string)] = row[j+1]
				}
				if m["index"] != i || m["count_old"] != len(tc.old) || m["count_new"] != len(tc.list) {
					t.Errorf("line %d: %v", i, m)
				}
				d, _ := m["differs"].(string)
				got = append(got, fmt.Sprintf("%s:%s", m["result"], d))
			}
			if s := strings.Join(got, " "); s != tc.want {
				t.Fatalf("got %q, want %q", s, tc.want)
			}
		})
	}
}

// The comparison is logged at registration and after a launch's exit, and a
// list that disagrees with the engine's changes nothing the agent reports.
func TestShadowDecidesNothing(t *testing.T) {
	var logs logLines
	e := newTenvWith(t, func(_ *Options, d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		d.SystemDevices = func(backend string, _ []agentproto.GPUStat) []hw.SystemDevice {
			if backend != "vulkan" {
				t.Errorf("backend %q", backend)
			}
			return []hw.SystemDevice{sysDev("Vulkan0", 1, 1, false, "amd"), sysDev("Vulkan1", 1, 1, false, "amd")}
		}
	})
	e.start()
	e.waitReady()
	lines := func(n int) []map[string]any {
		agenttest.Eventually(t, 10*time.Second, fmt.Sprint(n, " comparison lines"), func() bool { return len(logs.shadow()) >= n })
		return logs.shadow()
	}
	l := lines(2)
	// The raw flags: --shared-memory auto would make both true on Vulkan.
	if l[0]["result"] != "different" || l[0]["differs"] != "total,integrated" || l[0]["total_old_mib"] != 14336.0 || l[0]["free_diff_mib"] != 1.0-14010 ||
		l[0]["integrated_old"] != true || l[0]["integrated_new"] != false || l[0]["launch"] != false || l[1]["result"] != "only_new" {
		t.Fatalf("%v", l)
	}
	e.a.afterLaunchExit()
	lines(4)
	if d := e.pl.lastBeat().Devices; len(d) != 1 || d[0].Name != "Vulkan0" || d[0].TotalMiB != 14336 || d[0].FreeMiB != 14010 {
		t.Fatalf("the heartbeat's devices changed: %+v", d)
	}
}

// A system read that hangs holds up neither the agent nor a later device read,
// no second one starts beside it, and the log says so.
func TestShadowThatHangs(t *testing.T) {
	was := shadowLimit
	shadowLimit = 100 * time.Millisecond
	t.Cleanup(func() { shadowLimit = was })
	var logs logLines
	hang := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	e := newTenvWith(t, func(_ *Options, d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		d.SystemDevices = func(string, []agentproto.GPUStat) []hw.SystemDevice {
			mu.Lock()
			calls++
			mu.Unlock()
			<-hang
			return nil
		}
	})
	defer close(hang)
	e.start()
	e.waitReady()
	e.devOut.Store("Available devices:\n  Vulkan0: AMD Custom GPU 0405 (14336 MiB, 9000 MiB free)\n")
	e.a.afterLaunchExit()
	agenttest.Eventually(t, 10*time.Second, "the new figure", func() bool {
		d := e.pl.lastBeat().Devices
		return len(d) == 1 && d[0].FreeMiB == 9000
	})
	agenttest.Eventually(t, 10*time.Second, "the timeout and skipped lines", func() bool {
		got := map[any]bool{}
		for _, l := range logs.shadow() {
			got[l["result"]] = true
		}
		return got["timeout"] && got["skipped"] && len(got) == 2
	})
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("%d system reads, want 1", calls)
	}
}

// A comparison that panics is logged, and the agent runs on.
func TestShadowThatPanics(t *testing.T) {
	var logs logLines
	e := newTenvWith(t, func(_ *Options, d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		d.SystemDevices = func(string, []agentproto.GPUStat) []hw.SystemDevice { panic("bad file") }
	})
	e.start()
	e.waitReady()
	for n := 1; n <= 2; n++ { // the second shows that the first has given the way free
		agenttest.Eventually(t, 10*time.Second, "a line for the panic", func() bool { return len(logs.shadow()) == n })
		if l := logs.shadow()[n-1]; l["result"] != "failed" || l["why"] != "bad file" {
			t.Fatalf("%v", l)
		}
		agenttest.Eventually(t, 10*time.Second, "the comparison has ended", func() bool {
			e.a.mu.Lock()
			defer e.a.mu.Unlock()
			return !e.a.devShadow
		})
		e.a.afterLaunchExit()
	}
}

// While the engine lists no device, the agent reads again and again: the line
// comes once, and again when the system's own list changes, not when only its
// free memory does.
func TestShadowSaysNoDeviceOnce(t *testing.T) {
	var logs logLines
	var calls, free, total atomic.Int64
	total.Store(8000)
	e := newTenvWith(t, func(_ *Options, d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		d.SystemDevices = func(string, []agentproto.GPUStat) []hw.SystemDevice {
			calls.Add(1)
			return []hw.SystemDevice{sysDev("Vulkan0", total.Load(), free.Add(1), false, "amd")}
		}
	})
	e.devOut.Store("Available devices:\n  (none)\n")
	e.start()
	more := func() {
		n := calls.Load() + 5
		agenttest.Eventually(t, 10*time.Second, "five more comparisons", func() bool { return calls.Load() >= n })
	}
	more()
	if l := logs.shadow(); len(l) != 1 || l[0]["result"] != "only_new" {
		t.Fatalf("%v", l)
	}
	total.Store(9000)
	more()
	if l := logs.shadow(); len(l) != 2 || l[1]["total_new_mib"] != 9000.0 {
		t.Fatalf("%v", l)
	}
}

// A machine with no device, and a list the engine's program did not give.
func TestShadowWithoutAList(t *testing.T) {
	for out, want := range map[string]string{
		"Available devices:\n  (none)\n": "equal",
		"error while loading libraries":  "not_compared",
	} {
		t.Run(want, func(t *testing.T) {
			var logs logLines
			e := newTenvWith(t, func(_ *Options, d *Deps) {
				d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				d.SystemDevices = func(string, []agentproto.GPUStat) []hw.SystemDevice { return nil }
			})
			e.devOut.Store(out)
			e.start()
			agenttest.Eventually(t, 10*time.Second, "a comparison line", func() bool { return len(logs.shadow()) > 0 })
			if l := logs.shadow()[0]; l["result"] != want {
				t.Fatalf("%v", l)
			}
		})
	}
}

// nvidiaHW has an Nvidia GPU, and no exporter gives its statistics.
type nvidiaHW struct{ fakeHW }

func (nvidiaHW) GPUs() []hw.GPUInfo {
	return []hw.GPUInfo{{GPU: agentproto.GPU{Vendor: "nvidia"}, PCI: "0000:01:00.0"}}
}

// The wait for Nvidia statistics ends, and the line is then logged without them.
func TestShadowWaitsForNvidiaStatisticsOnlySoLong(t *testing.T) {
	was := shadowNvidiaWait
	shadowNvidiaWait = 600 * time.Millisecond
	t.Cleanup(func() { shadowNvidiaWait = was }) // runs after the agent's own stop
	var logs logLines
	e := newTenvWith(t, func(_ *Options, d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		d.Hardware = nvidiaHW{}
		d.SystemDevices = func(_ string, st []agentproto.GPUStat) []hw.SystemDevice {
			if len(st) != 0 {
				t.Errorf("statistics %+v", st)
			}
			return []hw.SystemDevice{sysDev("Vulkan0", hw.Unknown, hw.Unknown, false, "amd")}
		}
	})
	e.start()
	agenttest.Eventually(t, 10*time.Second, "a comparison line", func() bool { return len(logs.shadow()) > 0 })
	if l := logs.shadow()[0]; l["result"] != "no_figure" || l["free_diff_mib"] != nil {
		t.Fatalf("%v", l)
	}
}

func TestScrapedSince(t *testing.T) {
	st := func(status string, age int64) agentproto.Stats {
		return agentproto.Stats{Sources: map[string]agentproto.Source{agentproto.SourceNvidia: {Status: status, AgeMS: &age}}}
	}
	read := time.Now().Add(-5 * time.Second)
	if !scrapedSince(st(agentproto.SourceOK, 1000), read) || scrapedSince(st(agentproto.SourceOK, 60000), read) ||
		scrapedSince(st(agentproto.SourceStale, 1000), read) || scrapedSince(agentproto.Stats{}, read) {
		t.Fatal("scrapedSince")
	}
}
