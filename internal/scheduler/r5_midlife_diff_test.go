package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
)

// The policy differential's mid-life event (r5_policy_diff_test.go): the
// host-memory term while the instance serves.
//
// The scheduler raises a serving llama instance's host-memory term as it
// logs larger checkpoints: hostmem.go checkHostMemorySizes keeps the
// largest in ckptSeen at every step, reserve.go reservedShares adds
// hostTermOn to the host node's share (reserve.go:236), and what is
// reserved on the node (reservedOn) follows; nothing is evicted or warned
// about when the raise no longer fits. The twin's on_end, run by the core
// while the instance serves (scriptServingReduce), raises its role's
// reservation the same way. Go's figure is its reservation of m with the
// term of m as hosted on its node; the twin's is what its serving
// instance is reserved at, and between loads its next plan's need.

// polLiveScript is the twin of a counted llama profile whose checkpoint
// size the scheduler does not know: the host role's need is learned_need
// of the stated figure plus host_memory_raise_mib, and load_log_on_end
// with live_args raises the serving instance's reservation as checkpoints
// are logged.
const polLiveScript = `
load("@llama//llama.star", "LOG_MATCH", "host_memory_raise_mib", "learned_need", "live_args", "load_log_on_end", "load_log_on_ready", "log_placement")

on_ready = load_log_on_ready
on_end = load_log_on_end

PROF = {"extra_args": [], "parallel": 1}
CL = {"count_host_memory": True, "ctx_checkpoints": 32, "cache_ram_mib": 0, "node_host_cache_ram_mib": 512}
CK = {"family": "recurrent", "cell_mib": 0.0, "unknown": True}

def plan(req, fleet):
    o = req.options
    e = engine("llama")
    stated = int(o["stated_a"])
    pl = log_placement([{"node": "a", "endpoint": "", "buffers_mib": int(o["buffers_a"])}], "a")
    args = {"placement": pl, "ckpt": CK, "parallel": 1, "live": live_args("host", stated, PROF, CL, False)}
    m = fleet.measured("twin-live", "a", e)
    need = learned_need(stated + host_memory_raise_mib(PROF, CL, CK, m), m, args, False)
    r = role("a", e, program = "serve", name = "host", serves = True, args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = need))
    return plan([r], api = "chat", log_match = LOG_MATCH, measure_key = "twin-live", reduce_args = args)
`

// polCkpt is llama-server's line for a context checkpoint of size mib.
func polCkpt(i int, mib string) string {
	return fmt.Sprintf("2.%03d I slot update_slots: id  0 | task %d | created context checkpoint %d of 32 (pos_min = 0, pos_max = 99, n_tokens = 100, size = %s MiB)", i, i, i%32+1, mib)
}

func TestR5_MidLifeRaiseMatchesGo(t *testing.T) {
	withLlamaLib(t)
	ck := estimate.Ckpt{Family: gguf.FamilyRecurrent, Unknown: true, FileBytes: 1 << 32}
	needDB := openNeedStore(t)
	mdb, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mdb.Close() })
	mst, err := measure.Open(mdb)
	if err != nil {
		t.Fatal(err)
	}
	goSide := newPolGo(t, needDB, false, false, polBuild1, false)
	gh := goSide.h
	gh.c.needs = ckptNeeds{NeedProvider: gh.c.needs, ck: ck}
	gh.cfg.Defaults.CountHostMemory, gh.cfg.Defaults.CtxCheckpoints, gh.cfg.Defaults.NodeHostCacheRAMMiB = true, 32, 512
	hosted := *gh.cfg.Profiles["m"]
	hosted.Host = core.HostNode
	goLive := func() int {
		pl := gh.forcedPlacement("m")
		hpl := pl
		hpl.Host = pl.Nodes[0].ID
		return goSide.reserved()["a"] + gh.c.hostTermOn(&hosted, hpl, "a")
	}
	start := goLive()
	opts := map[string]string{"nodes": "a", "fill_reserve_kib_per_token": "0",
		"stated_a": fmt.Sprint(start), "buffers_a": fmt.Sprint(int(polModel + polKV + polCompute))}
	twin := newPolTwin(t, mst, false, opts, "b1", false)
	th := twin.h
	th.editProfile("t", func(p *core.Profile) { p.Script = polLiveScript })
	th.cfg.Defaults.MarginMeasuredMiB = 0
	twinLive := func() int {
		in := th.inst("t")
		rs, _ := th.c.reservedShares(in.prof, in.placement)
		if len(rs) != 1 {
			t.Fatalf("twin: reservation %+v", rs)
		}
		return rs[0].Total
	}

	var d struct {
		n     int
		diffs []string
	}
	rose := 0
	compare := func(at string, g, w int) {
		d.n++
		if g != w {
			d.diffs = append(d.diffs, fmt.Sprintf("%s: go reserves %d, the twin %d", at, g, w))
		}
		if g > start {
			rose++
		}
	}
	compare("before any load", goLive(), twin.reserved()["a"])
	loads := [][][]string{
		{{polCkpt(1, "40.500")}, {polCkpt(2, "41.250"), polCkpt(3, "12.000")}, {polCkpt(4, "30.000")}},
		{{polCkpt(1, "20.000")}, {polCkpt(2, "45.125")}},
	}
	for li, batches := range loads {
		// Go: the instance m, its log fed as the pool feeds it
		gw := gh.request("m")
		l := gh.lastLaunch()
		ids := map[core.NodeID]string{}
		for _, wk := range l.spec.Workers {
			ids[wk.Node] = "l-" + string(wk.Node)
		}
		gh.step(evWorkersLaunched{iid: l.spec.IID, res: WorkerResult{LaunchIDs: ids}})
		ll := llama.NewLoadLog()
		for _, s := range logLines([]string{"a"}, nil, func(string) string { return "RPC0[" + addrA + "]" }) {
			ll.Feed(s)
		}
		ch := gh.child("m")
		ch.load = ll.Snapshot()
		gh.healthy("m")
		gr := gh.granted(gw)
		// the twin
		tw := th.request("t")
		f := th.lastGeneric().LogFilter
		for _, s := range logLines([]string{"a"}, nil, func(string) string { return "Vulkan0" }) {
			f.Feed(s)
		}
		th.healthy("t")
		tgr := th.granted(tw)
		compare(fmt.Sprintf("load %d ready", li+1), goLive(), twinLive())
		for bi, batch := range batches {
			for _, s := range batch {
				ll.Feed(s)
				ch.mu.Lock()
				ch.load = ll.Snapshot()
				ch.mu.Unlock()
				gh.step(evTick{})
				f.Feed(s)
			}
			th.advance(ServingReduceEvery + time.Second)
			th.step(evTick{})
			compare(fmt.Sprintf("load %d, serving, after batch %d", li+1, bi+1), goLive(), twinLive())
		}
		gh.release(gr)
		th.release(tgr)
		gh.step(evUnload{profile: "m", force: true})
		polSettle(gh, 0)
		flushNeeds(gh, needDB)
		th.unloadNow("t")
		polSettle(th, 0)
		applyMeasureOps(mst, th.c.takeNeedOps(), th.c.log)
		compare(fmt.Sprintf("after load %d", li+1), goLive(), twin.reserved()["a"])
	}
	t.Logf("%d comparisons, %d differences; the figure rose above the start in %d", d.n, len(d.diffs), rose)
	for _, s := range d.diffs {
		t.Error(s)
	}
	if d.n < 9 || rose < 6 {
		t.Fatalf("%d comparisons, %d raised: the sequence shrank", d.n, rose)
	}
}

// A raise is bounded in rate: lines that keep coming within
// ServingReduceEvery start no second run, and a run starts only when new
// lines matched.
func TestMeasure_ServingReduceIsBounded(t *testing.T) {
	withLlamaLib(t)
	h, _ := scriptHarness(t)
	h.holdReduces = true
	h.scripted("t", polLiveScript)
	p := h.cfg.Profiles["t"]
	p.Options = map[string]string{"stated_a": "8000", "buffers_a": "7000"}
	h.viewChanged()
	w := h.request("t")
	f := h.lastGeneric().LogFilter
	f.Feed("1.0 I load_tensors: Vulkan0 model buffer size = 6000.00 MiB")
	h.healthy("t")
	h.release(h.granted(w))
	served := 0 // serving runs started so far
	ends := func() int {
		for _, r := range h.heldReduces {
			if r.serving {
				served++
			}
		}
		h.heldReduces = nil
		return served
	}
	run := func() {
		held := h.heldReduces
		h.heldReduces = nil
		for _, r := range held {
			if r.serving {
				served++
			}
			h.step(h.runReduce(r))
		}
	}
	h.advance(ServingReduceEvery * 2)
	h.step(evTick{})
	if n := ends(); n != 0 {
		t.Fatalf("%d serving runs with no new line", n)
	}
	f.Feed(polCkpt(1, "40.500"))
	h.step(evTick{})
	run()
	if served != 1 {
		t.Fatalf("%d serving runs after a new line, want 1", served)
	}
	before := h.inst("t").script.plan.Roles[0].Needs.DeviceMiB
	f.Feed(polCkpt(2, "41.000"))
	h.advance(ServingReduceEvery / 2)
	h.step(evTick{})
	if n := ends(); n != 1 {
		t.Fatalf("%d serving runs within the interval, want 1", n)
	}
	h.advance(ServingReduceEvery)
	h.step(evTick{})
	run()
	if served != 2 {
		t.Fatalf("%d serving runs after the interval, want 2", served)
	}
	after := h.inst("t").script.plan.Roles[0].Needs.DeviceMiB
	f.Feed(polCkpt(3, "10.000"))
	h.advance(ServingReduceEvery)
	h.step(evTick{})
	run()
	if last := h.inst("t").script.plan.Roles[0].Needs.DeviceMiB; before <= 8000 || after <= before || last != after {
		t.Fatalf("needs %d, %d, %d: want a raise above 8000, a larger one, then no lowering", before, after, last)
	}
}

// A serving instance's on_end raises its reservation and never lowers it,
// and the device and system figures each only go up; a result that raises
// is stored as the row's reduced_end at once (review S2, second round),
// one that raises nothing is not.
func TestMeasure_ServingNeedsNeverLower(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("t", `
def on_ready(lines, need):
    return {}

def on_end(lines, need, info):
    n = len(lines)
    if not info["serving"]:
        return {"end": n}
    return {"needs": {"host": {"device_mib": [0, 5000, 4500, 6000][n], "ram_mib": [0, 100, 300, 200][n]}}}

def plan(req, fleet):
    r = role("a", engine("fake"), program = "serve", name = "host", serves = True, args = ["--port", PORT],
             env = {"API_KEY": KEY}, needs = mem(device_mib = 4000, ram_mib = 200))
    return plan([r], api = "chat", log_match = ["^x"], measure_key = "live-k")
`)
	w := h.request("t")
	f := h.lastGeneric().LogFilter
	h.healthy("t")
	h.release(h.granted(w))
	stored := func() string {
		for id, e := range h.c.meas.rows {
			if id.Key == "live-k" {
				return string(e.row.ReducedEnd)
			}
		}
		return ""
	}
	want := []struct {
		dev, ram int64
		stored   string
	}{
		{5000, 200, `"device_mib":5000`}, // raised: stored
		{5000, 300, `"ram_mib":300`},     // raised: stored
		{6000, 300, `"device_mib":6000`}, // raised: stored
	}
	for i, n := range want {
		f.Feed(fmt.Sprintf("x %d", i))
		h.advance(ServingReduceEvery)
		h.step(evTick{})
		if got := h.inst("t").script.plan.Roles[0].Needs; got.DeviceMiB != n.dev || got.RAMMiB != n.ram {
			t.Fatalf("after line %d: reserved at %+v, want device %d, RAM %d", i+1, got, n.dev, n.ram)
		}
		if s := stored(); !strings.Contains(s, n.stored) {
			t.Fatalf("after line %d: the row's reduced_end is %s, want the raise (%s)", i+1, s, n.stored)
		}
	}
	// a fourth line: the script's table ends, so on_end fails; nothing
	// raised, nothing stored
	before := stored()
	f.Feed("x 3")
	h.advance(ServingReduceEvery)
	h.step(evTick{})
	if s := stored(); s != before {
		t.Fatalf("a run that raised nothing stored %s", s)
	}
}
