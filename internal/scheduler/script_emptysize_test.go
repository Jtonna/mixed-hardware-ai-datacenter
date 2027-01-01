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
	h := newHarness(t).nodes(smallNode("node-1", 2, 16000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.cfg.Defaults.MinHold = 0
	h.c.agents = true
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"node-1": {Name: "node-1", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 16000},
	}}
	h.scripted("m-a", scriptOn("node-1", "chat", 6000, 0, "on_demand"))
	h.scripted("m-b", src)

	wa := h.request("m-a")
	h.healthy("m-a")
	h.release(h.granted(wa))
	h.view.modify("node-1", func(n *core.Node) { n.FreeMiB = 10000 })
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

// The evicted model is asked for again and loads while the first request still
// waits. That request evicted it once and does not again: it ends with the
// queue_timeout answer. A new request may evict it.
func TestScriptEmptySize_EvictsTheSameModelOnce(t *testing.T) {
	for name, src := range emptySizeScripts {
		t.Run(name, func(t *testing.T) {
			h, w := evictedThenTaken(t, src)
			h.cfg.Defaults.TTL = 24 * time.Hour // m-a stays unless it is evicted
			wa := h.request("m-a")
			h.healthy("m-a")
			iid := h.inst("m-a").iid
			h.release(h.granted(wa))
			h.view.modify("node-1", func(n *core.Node) { n.FreeMiB = 3000 })
			for i := 0; i < 200; i++ { // well past m-a's hold, to queue_timeout
				if _, ok := h.peek(w); ok {
					break
				}
				h.advance(5 * time.Second)
				h.viewChanged()
				if in := h.c.insts["m-a"]; in == nil || in.iid != iid || in.state != stReady {
					t.Fatalf("m-a was evicted a second time for the same request, after %d s", 5*(i+1))
				}
			}
			e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
			for _, want := range []string{"within queue_timeout", "node node-1 is held by m-a", "12000 MiB", "2000 MiB free"} {
				if !strings.Contains(e.Message, want) {
					t.Errorf("message %q lacks %q", e.Message, want)
				}
			}
			if e.RetryAfter == 0 {
				t.Errorf("no Retry-After: %+v", e)
			}
			h.noEntry("m-b")

			w = h.request("m-b")
			h.noInst("m-a") // evicted for the new request
			nodeEmpty(h)
			h.settleAll()
			h.wantState("m-b", "starting")
			h.healthy("m-b")
			h.release(h.granted(w))
		})
	}
}

// The same bound for a model unloaded for a role on the scheduler's machine.
func TestScriptEmptySize_EvictsTheSameHostedModelOnce(t *testing.T) {
	h := localHarness(t, 9000) // budget 7800
	h.cfg.Defaults.TTL = 24 * time.Hour
	h.scripted("m-a", serverShaped("a", 3000))
	h.scripted("m-b", serverShaped("d", 7000))
	h.release(h.localUp("m-a", "a"))
	h.advance(time.Minute) // past its hold
	h.memAvailable(9000)
	h.autoExit = false
	w := h.request("m-b")
	h.wantClaim("m-b", "d")
	h.memAvailable(6000) // something else takes memory while m-a stops
	h.exitChild(h.inst("m-a").iid, instanceExit(0))
	h.autoExit = true
	h.settleAll()
	h.noInst("m-a")
	h.pending(w)

	h.release(h.localUp("m-a", "a"))
	iid := h.inst("m-a").iid
	for i := 0; i < 24; i++ {
		h.advance(5 * time.Second)
		h.memAvailable(9000) // enough for m-b, were m-a gone
		h.viewChanged()
		if in := h.c.insts["m-a"]; in == nil || in.iid != iid || in.state != stReady {
			t.Fatalf("m-a was evicted a second time for the same request, after %d s", 5*(i+1))
		}
	}
	h.pending(w)
}

// Only a stopped model counts as evicted: one that was draining when the claim
// was dropped went on serving, and may still be evicted for the request.
func TestScriptEmptySize_ADrainingVictimIsNotCounted(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("m-a", scriptOn("a", "chat", 6000, 0, "on_demand"))
	h.scripted("m-b", scriptOn("a", "chat", 12000, 0, "on_demand"))
	wa := h.request("m-a")
	h.healthy("m-a")
	g := h.granted(wa) // busy
	w := h.request("m-b")
	h.advance(h.cfg.Defaults.DrainAfter + time.Second)
	h.wantState("m-a", "draining")
	h.c.dropClaim(h.entry("m-b"))
	h.wantState("m-a", "ready")
	if got := h.c.evictedFor("m-b"); len(got) != 0 {
		t.Fatalf("counted as evicted: %v", got)
	}
	h.release(g)
	h.settleAll()
	h.noInst("m-a")
	if got := h.c.evictedFor("m-b"); len(got) != 0 {
		t.Fatalf("the list outlived the entry: %v", got)
	}
	h.healthy("m-b")
	h.release(h.granted(w))
}

// memAvailable posts a reading of the scheduler machine's memory (32000 MiB
// in all).
func (h *harness) memAvailable(mib int) {
	h.t.Helper()
	h.step(evLocalMem{mem: LocalMem{AvailableMiB: mib, TotalMiB: 32000}, at: h.clk.Now()})
}
