package scheduler

import (
	"fmt"
	"strings"
	"testing"
)

// What a serving instance's on_end does to its reservation while the
// instance serves (scriptServingReduce).

// liveScript is a profile whose checkpoint size is not known: its on_end
// raises the serving instance's reservation as checkpoints are logged.
const liveScript = `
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
    m = fleet.measured("live-m", "a", e)
    need = learned_need(stated + host_memory_raise_mib(PROF, CL, CK, m), m, args, False)
    r = role("a", e, program = "serve", name = "host", serves = True, args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = need))
    return plan([r], api = "chat", log_match = LOG_MATCH, measure_key = "live-m", reduce_args = args)
`

// checkpointLine is llama-server's line for a context checkpoint of size mib.
func checkpointLine(i int, mib string) string {
	return fmt.Sprintf("2.%03d I slot update_slots: id  0 | task %d | created context checkpoint %d of 32 (pos_min = 0, pos_max = 99, n_tokens = 100, size = %s MiB)", i, i, i%32+1, mib)
}

// A raise is bounded in rate: lines that keep coming within
// ServingReduceEvery start no second run, and a run starts only when new
// lines matched.
func TestMeasure_ServingReduceRate(t *testing.T) {
	withEngineLib(t)
	h, _ := scriptHarness(t)
	h.holdReduces = true
	h.scripted("t", liveScript)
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
	f.Feed(checkpointLine(1, "40.500"))
	h.step(evTick{})
	run()
	if served != 1 {
		t.Fatalf("%d serving runs after a new line, want 1", served)
	}
	before := h.inst("t").script.plan.Roles[0].Needs.DeviceMiB
	f.Feed(checkpointLine(2, "41.000"))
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
	f.Feed(checkpointLine(3, "10.000"))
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
func TestMeasure_ServingNeedsOnlyGoUp(t *testing.T) {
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
