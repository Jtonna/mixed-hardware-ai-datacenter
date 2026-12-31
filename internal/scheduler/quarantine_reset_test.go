package scheduler

import (
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The quarantine level (design 8.4) with nodes managed by agents, where no
// pre-flight runs: a load that becomes ready on a node resets it.

// quarantineResetHarness: agents membership, one node and script profile m-a
// on it.
func quarantineResetHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t).nodes(core.Node{ID: "node-1", Hostname: "node-1", Online: true, Addr: "192.0.2.2:50052",
		TotalMiB: 16000, FreeMiB: 15000, Priority: 1, HeadroomMiB: 1000, SharedMemory: true, LinkMBs: 11, Settle: 3 * time.Second})
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"node-1": {Name: "node-1", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000},
	}}
	h.scripted("m-a", scriptOn("node-1", "chat", 4000, 500, "on_demand"))
	return h
}

// loseNode takes node-1 offline under m-a's instance, which quarantines it,
// and checks for how long.
func loseNode(t *testing.T, h *harness, want time.Duration) {
	t.Helper()
	h.view.modify("node-1", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	if got := h.c.ns("node-1").quarUntil.Sub(h.clk.Now()); got != want {
		t.Fatalf("quarantined for %v (level %d), want %v", got, h.c.ns("node-1").quarLevel, want)
	}
}

// nodeBack brings node-1 back and lets a quarantine of d end.
func nodeBack(t *testing.T, h *harness, d time.Duration) {
	t.Helper()
	h.view.modify("node-1", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	h.advance(d)
	h.viewChanged()
	if h.c.quarantined("node-1") {
		t.Fatalf("still quarantined after %v", d)
	}
}

func TestQuarantineReset_SuccessfulLoadWithAgents(t *testing.T) {
	h := quarantineResetHarness(t)
	h.release(h.ready("m-a"))
	loseNode(t, h, quarantineBase)
	nodeBack(t, h, quarantineBase)

	h.release(h.ready("m-a")) // a load succeeds on the node in between
	loseNode(t, h, quarantineBase)
}

// A load that only started proves nothing: the level still rises.
func TestQuarantineReset_NotByAnUnfinishedLoad(t *testing.T) {
	h := quarantineResetHarness(t)
	h.request("m-a")
	h.wantState("m-a", "starting")
	loseNode(t, h, quarantineBase)
	nodeBack(t, h, quarantineBase)

	h.wantState("m-a", "starting") // the requeued request loads again
	loseNode(t, h, 2*quarantineBase)
}

// Every node of the instance is reset, a helper's as well as the serving
// role's: each of them held its part of the load that worked.
func TestQuarantineReset_EveryNodeOfATwoRoleLoad(t *testing.T) {
	h := quarantineResetHarness(t)
	h.view.set(append(h.view.Nodes(), core.Node{ID: "node-2", Hostname: "node-2", Online: true, Addr: "192.0.2.3:50052",
		TotalMiB: 16000, FreeMiB: 15000, Priority: 2, HeadroomMiB: 1000, SharedMemory: true, LinkMBs: 11, Settle: 3 * time.Second})...)
	h.c.view.(*scriptView).facts["node-2"] = EngineNodeFacts{Name: "node-2", Platform: "linux-x86_64",
		Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}
	h.scripted("m-b", `
def plan(req, fleet):
    e = engine("fake")
    w = role("node-2", e, program = "serve", name = "helper", args = ["--port", PORT, "--host", BIND], needs = mem(device_mib = 2000))
    s = role("node-1", e, program = "serve", name = "serving", serves = True, args = ["--port", PORT, "--peer", addr("helper")],
             env = {"API_KEY": KEY}, needs = mem(device_mib = 3000))
    return plan([w, s], api = "chat", ready_timeout_s = 90)
`)
	h.viewChanged()
	nodes := []core.NodeID{"node-1", "node-2"}
	quarantineBoth := func(want time.Duration) {
		t.Helper()
		for _, id := range nodes {
			h.c.quarantine(id, errBoom)
			if got := h.c.ns(id).quarUntil.Sub(h.clk.Now()); got != want {
				t.Errorf("%s quarantined for %v, want %v", id, got, want)
			}
		}
		h.advance(want)
	}
	quarantineBoth(quarantineBase)
	quarantineBoth(2 * quarantineBase)

	w := h.request("m-b")
	h.rolesUp(map[core.NodeID]string{"node-2": "192.0.2.3:50101"})
	h.healthy("m-b")
	h.release(h.granted(w))
	if got := len(h.nodesOf("m-b")); got != 2 {
		t.Fatalf("m-b runs on %d nodes, want 2", got)
	}
	quarantineBoth(quarantineBase)
}
