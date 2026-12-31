package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Issue #116: memory that something else uses on a node for the moment is not
// the node's empty size. A script load that evicts an instance and then finds
// that memory taken waits; it is not refused as "can never fit", neither then
// nor later.

// emptySizeScripts: the same 12000 MiB load with its node named by the script,
// and placed by fleet.place.
var emptySizeScripts = map[string]string{
	"named": scriptOn("node-1", "chat", 12000, 0, "on_demand"),
	"placed": `
def plan(req, fleet):
    e = engine("fake")
    p = fleet.place(12000, max_nodes = 1, evict = True)
    if not p.ok:
        if p.reason == "no_fit":
            fleet.wait(p.message)
        fail(p.reason + ": " + p.message)
    r = role(p.nodes[0].node, e, program = "serve", args = ["--port", PORT], needs = mem(device_mib = 12000), name = "serve")
    return plan([r], api = "chat", ready_timeout_s = 120)
`,
}

// evictedThenTaken: node-1 (16000 MiB, 1000 of it headroom) holds m-a, idle.
// m-b (src, 12000 MiB) is requested, which evicts m-a; while m-a stops,
// something that is not ours takes memory there, so 9000 MiB are free when
// m-b's claim is judged. It returns m-b's request.
func evictedThenTaken(t *testing.T, src string) (*harness, *waiter) {
	t.Helper()
	h := newHarness(t).nodes(ps5("node-1", 2, 16000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.cfg.Defaults.MinHold = 0
	h.c.agents = true
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"node-1": {Name: "node-1", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 16000},
	}}
	h.scripted("m-a", scriptOn("node-1", "chat", 10000, 0, "on_demand"))
	h.scripted("m-b", src)

	wa := h.request("m-a")
	h.healthy("m-a")
	h.release(h.granted(wa))
	h.view.modify("node-1", func(n *core.Node) { n.FreeMiB = 6000 })
	h.viewChanged()

	h.autoExit = false
	w := h.request("m-b")
	h.advance(time.Second)
	h.wantClaim("m-b", "node-1")
	h.view.modify("node-1", func(n *core.Node) { n.FreeMiB = 9000 })
	h.exitChild(h.inst("m-a").iid, instanceExit(0))
	h.autoExit = true
	h.settleAll() // the node settles and the just-released window ends
	h.advance(5 * time.Second)
	h.viewChanged() // the claim is judged
	h.noInst("m-a")
	if ns := h.c.ns("node-1"); ns.claim != "" || ns.holder != "" {
		t.Fatalf("node-1 is claimed by %q, held by %q; want it let go", ns.claim, ns.holder)
	}
	if n := len(h.generics); n != 1 {
		t.Fatalf("%d launches, want m-a's only", n)
	}
	return h, w
}

// nodeEmpty: the other software let go of its memory on node-1.
func nodeEmpty(h *harness) {
	h.t.Helper()
	h.view.modify("node-1", func(n *core.Node) { n.FreeMiB = 16000 })
	h.viewChanged()
}

func TestScriptEmptySize_WaitsWhileTheMemoryIsTakenThenLoads(t *testing.T) {
	for name, src := range emptySizeScripts {
		t.Run(name, func(t *testing.T) {
			h, w := evictedThenTaken(t, src)
			if a, ok := h.peek(w); ok {
				t.Fatalf("the waiting request was answered while the memory was only taken for now: %+v", a.err)
			}
			nodeEmpty(h)
			h.advance(6 * time.Second) // a waiting script is run again after 5 s
			h.wantState("m-b", "starting")
			h.healthy("m-b")
			h.release(h.granted(w))
		})
	}
}

func TestScriptEmptySize_AcceptedADayLaterOnTheEmptyNode(t *testing.T) {
	for name, src := range emptySizeScripts {
		t.Run(name, func(t *testing.T) {
			h, w := evictedThenTaken(t, src)
			if _, ok := h.peek(w); !ok {
				h.cancel(w) // the first caller gives up; nothing loads there meanwhile
			}
			nodeEmpty(h)
			h.advance(24 * time.Hour)
			h.viewChanged()
			w = h.request("m-b")
			if a, ok := h.peek(w); ok {
				t.Fatalf("a new request was answered 24 h later with the node empty: %+v", a.err)
			}
			h.wantState("m-b", "starting")
			h.healthy("m-b")
			h.release(h.granted(w))
		})
	}
}

// The guard: more than the node has with nothing on it (15000 MiB after the
// headroom) is refused at once, as before, also on a node whose memory was
// taken after an eviction.
func TestScriptEmptySize_LargerThanTheEmptyNodeIsStillRefused(t *testing.T) {
	h, w := evictedThenTaken(t, emptySizeScripts["named"])
	if _, ok := h.peek(w); !ok {
		h.cancel(w)
	}
	h.scripted("m-c", scriptOn("node-1", "chat", 15001, 0, "on_demand"))
	refused := func(when string) {
		t.Helper()
		e := h.failed(h.request("m-c"), http.StatusServiceUnavailable, ReasonDoesNotFit)
		if !strings.Contains(e.Message, "can never fit") || e.RetryAfter != 0 {
			t.Fatalf("%s: %+v", when, e)
		}
	}
	refused("memory taken")
	nodeEmpty(h)
	refused("node empty")
}
