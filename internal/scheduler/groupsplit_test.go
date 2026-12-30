package scheduler

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// The example script examples/engines/llama/profiles/group-split.star in the
// scheduler: a pinned host and any 2 free nodes of a platform. Which states
// of a node keep it out, and what a request does when too few are free.

const groupZone, groupPC = "linux-x86_64-vulkan", "linux-x86_64-cuda"

// groupHarness is a host "d" (a discrete GPU) and four shared-memory nodes
// z1 ... z4 with room for one part each, and the profile "g".
func groupHarness(t *testing.T) (*harness, *scriptView) {
	t.Helper()
	h, sv := scriptHarness(t)
	h.view.remove("a")
	delete(sv.facts, "a")
	pc := sv.facts["d"]
	pc.Platform, pc.Capabilities = groupPC, []string{agentproto.CapGenericLaunch, agentproto.CapHostLaunch, agentproto.CapHostDeviceLast}
	pc.Devices = []script.Device{{Kind: "cuda", Name: "CUDA0", TotalMiB: 8000, FreeMiB: 7000}}
	sv.facts["d"] = pc
	for i, id := range []string{"z1", "z2", "z3", "z4"} {
		h.view.set(sharedMemNode(id, 11+i, 13000))
		sv.facts[core.NodeID(id)] = EngineNodeFacts{Name: id, Platform: groupZone, Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 13000}
	}

	lib, err := os.ReadFile(llamalib.Path())
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(filepath.Dir(llamalib.Path()), "..", "profiles", "group-split.star"))
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"llama-server", "rpc-server"}
	testScriptHost.engines["llama/b1"] = script.Engine{Name: "llama", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string][]string{groupZone: files, groupPC: files},
		Digests:   map[string]string{groupZone: "dz", groupPC: "dp"}, Lib: map[string][]byte{"llama.star": lib}}
	testScriptHost.files["example-9b.gguf"] = 9000
	t.Cleanup(func() {
		delete(testScriptHost.engines, "llama/b1")
		delete(testScriptHost.files, "example-9b.gguf")
	})
	p := h.scripted("g", string(src))
	p.Engines = map[string]string{"llama": "b1"}
	p.Options = map[string]string{"model": "example-9b.gguf", "ctx": "8192", "host": "d", "group_platform": groupZone, "workers": "2", "n_layer": "40",
		"weight_1": "20", "weight_2": "40", "weight_3": "40", "device_mib_1": "3000", "device_mib_2": "6000", "device_mib_3": "6000",
		"figures_build": "b1", "figures_digests": groupZone + "=files:dz," + groupPC + "=files:dp"}
	return h, sv
}

// groupWorkers are the nodes of the newest worker launch, sorted; nil when
// there was none.
func groupWorkers(h *harness) []core.NodeID {
	if len(h.wlaunches) == 0 {
		return nil
	}
	var out []core.NodeID
	for id := range launchTargets(h.lastLaunch()) {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func wantWorkers(t *testing.T, h *harness, want ...core.NodeID) {
	t.Helper()
	if got := groupWorkers(h); !slices.Equal(got, want) {
		t.Fatalf("workers launched on %v, want %v\ntrace:\n%s", got, want, strings.Join(h.trace, "\n"))
	}
}

// A node in any of these states gets no part while others are free.
func TestGroupSplit_NodesThatTakeNoPart(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(h *harness, sv *scriptView)
	}{
		{"paused", func(h *harness, _ *scriptView) { h.view.modify("z1", func(n *core.Node) { n.Paused = true }) }},
		{"held back after a refused launch", func(h *harness, _ *scriptView) { h.c.ns("z1").agentHold = h.clk.Now().Add(time.Hour) }},
		{"settling after a projection pass", func(h *harness, _ *scriptView) {
			ns := h.c.ns("z1")
			ns.passEnded, ns.releasedAt, ns.expectStop, ns.heldChanged = h.clk.Now(), h.clk.Now(), true, h.clk.Now()
		}},
		{"excluded", func(h *harness, _ *scriptView) { h.cfg.ExcludeNodes = []string{"z1"} }},
		{"no_auto", func(h *harness, _ *scriptView) { h.cfg.NoAutoNodes = []string{"z1"} }},
		{"offline", func(h *harness, _ *scriptView) { h.view.modify("z1", func(n *core.Node) { n.Online = false }) }},
		{"another platform", func(_ *harness, sv *scriptView) {
			f := sv.facts["z1"]
			f.Platform = groupPC
			sv.facts["z1"] = f
		}},
		{"full", func(h *harness, _ *scriptView) { h.view.modify("z1", func(n *core.Node) { n.FreeMiB = 6500 }) }}, // 6000 + 1000 headroom
	} {
		t.Run(c.name, func(t *testing.T) {
			h, sv := groupHarness(t)
			c.set(h, sv)
			h.viewChanged()
			h.request("g")
			wantWorkers(t, h, "z2", "z3")
		})
	}
	t.Run("none of them", func(t *testing.T) {
		h, _ := groupHarness(t)
		h.request("g")
		wantWorkers(t, h, "z1", "z2")
	})
}

// With host_from_group the host's part keeps off the same nodes: here z1,
// the first choice, is out.
func TestGroupSplit_HostFromTheGroup(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(h *harness)
		host core.NodeID
	}{
		{"none", func(*harness) {}, "z1"},
		{"paused", func(h *harness) { h.view.modify("z1", func(n *core.Node) { n.Paused = true }) }, "z2"},
		{"held back after a refused launch", func(h *harness) { h.c.ns("z1").agentHold = h.clk.Now().Add(time.Hour) }, "z2"},
		{"excluded", func(h *harness) { h.cfg.ExcludeNodes = []string{"z1"} }, "z2"},
		{"full", func(h *harness) { h.view.modify("z1", func(n *core.Node) { n.FreeMiB = 3500 }) }, "z2"}, // 3000 + 1000 headroom
	} {
		t.Run(c.name, func(t *testing.T) {
			h, sv := groupHarness(t)
			for _, id := range []core.NodeID{"z1", "z2", "z3", "z4"} {
				f := sv.facts[id]
				f.Capabilities = append(f.Capabilities, agentproto.CapHostLaunch, agentproto.CapHostDeviceLast)
				f.Devices = []script.Device{{Kind: "vulkan", Name: "Vulkan0", TotalMiB: 16000, FreeMiB: 13000}}
				sv.facts[id] = f
			}
			o := h.cfg.Profiles["g"].Options
			delete(o, "host")
			o["host_from_group"] = "true"
			o["figures_digests"] = groupZone + "=files:dz"
			c.set(h)
			h.viewChanged()
			h.request("g")
			workers := groupWorkers(h)
			if len(workers) != 2 || slices.Contains(workers, c.host) || (c.host != "z1" && slices.Contains(workers, "z1")) {
				t.Fatalf("workers on %v, want two others than z1 and the host %s", workers, c.host)
			}
			if got := h.inst("g").placement.Host; got != c.host {
				t.Fatalf("host %s, want %s", got, c.host)
			}
		})
	}
}

// holdOn loads a one-node model of ours on node id and returns its grant.
func holdOn(t *testing.T, h *harness, name, id string) *grant {
	t.Helper()
	h.scripted(name, strings.ReplaceAll(scriptOn(id, "chat", 6000, 0, "on_demand"), `engine("fake")`, `engine("fake2")`))
	w := h.request(name)
	h.healthy(name)
	return h.granted(w)
}

// Three of four nodes hold models of ours: the load takes the free one and
// names one held node. While that one serves, the request waits and nothing
// is launched; once it is idle past its hold time it is evicted, alone, and
// the parts start.
func TestGroupSplit_TooFewFree(t *testing.T) {
	h, _ := groupHarness(t)
	h.c.cfg.Defaults.DrainAfter = time.Hour
	testScriptHost.engines["fake2/b1"] = script.Engine{Name: "fake2", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string][]string{groupZone: {"serve"}}, Digests: map[string]string{groupZone: "f2"}}
	t.Cleanup(func() { delete(testScriptHost.engines, "fake2/b1") })
	g1 := holdOn(t, h, "m1", "z1")
	holdOn(t, h, "m2", "z2")
	holdOn(t, h, "m3", "z3")

	w := h.request("g")
	h.pending(w)
	h.advance(h.cfg.Defaults.MinHold + time.Second) // past the hold time; the models still serve
	h.pending(w)
	wantWorkers(t, h)

	h.release(g1)
	h.advance(scriptReplan + time.Second)
	h.advance(time.Minute) // z1 settles
	wantWorkers(t, h, "z1", "z4")
	for _, m := range []string{"m2", "m3"} {
		h.wantState(m, "ready")
	}
}

// No held node to wait for and too few with room: the request waits, naming
// the shortage, and no full node is used. It starts when a node has room
// again, or is answered at queue_timeout.
func TestGroupSplit_TooFewWithRoom(t *testing.T) {
	short := "1 of the 2 nodes needed on platform " + groupZone
	fill := func(h *harness) {
		for _, id := range []core.NodeID{"z1", "z2", "z3"} {
			h.view.modify(id, func(n *core.Node) { n.FreeMiB = 6500 }) // 6000 + 1000 headroom needed
		}
		h.viewChanged()
	}
	h, _ := groupHarness(t)
	fill(h)
	w := h.request("g")
	h.pending(w)
	if e := h.c.entries["g"]; e == nil || !strings.Contains(e.held.text, short) {
		t.Fatalf("entry %+v: want it held by the shortage", e)
	}
	h.advance(2 * scriptReplan)
	h.pending(w)
	wantWorkers(t, h)
	h.view.modify("z2", func(n *core.Node) { n.FreeMiB = 13000 })
	h.advance(scriptReplan)
	h.viewChanged()
	wantWorkers(t, h, "z2", "z4")

	h, _ = groupHarness(t)
	fill(h)
	w = h.request("g")
	h.advance(h.cfg.Defaults.QueueTimeout + scriptReplan)
	if e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy); !strings.Contains(e.Message, short) {
		t.Fatalf("%q, want the shortage named", e.Message)
	}
	wantWorkers(t, h)
}

// sharedMemNode is a node of the group whose device memory is system RAM.
func sharedMemNode(id string, n, free int) core.Node {
	return core.Node{ID: core.NodeID(id), Hostname: id, Online: true, Addr: fmt.Sprintf("192.0.2.%d:50052", n),
		TotalMiB: 16000, FreeMiB: free, Priority: 1, HeadroomMiB: 1000, SharedMemory: true, LinkMBs: 11, Settle: 3 * time.Second}
}
