package scheduler

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// sharedKeyScript is a one-node llama twin on key shared-k: stated 8000
// MiB, the projection's buffers 7000 MiB, the need learned_need's with
// the planning profile as the reader.
const sharedKeyScript = `
load("@llama//llama.star", "LOG_MATCH", "learned_need", "load_log_on_ready", "log_placement")

on_ready = load_log_on_ready

def plan(req, fleet):
    e = engine("llama")
    args = {"placement": log_placement([{"node": "a", "endpoint": "", "buffers_mib": 7000}], "a")}
    m = fleet.measured("shared-k", "a", e)
    need = learned_need(8000, m, args, False, req.profile)
    r = role("a", e, program = "serve", name = "host", serves = True, args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = need))
    return plan([r], api = "chat", log_match = LOG_MATCH, measure_key = "shared-k", reduce_args = args)
`

// Review S4 (second round), the trust boundary: profile B shares A's key
// and logs below the projection. B's own reservation is lowered; A's is
// not (another profile's mark may raise, not lower). A raise B logs counts
// for A too. A's own load with the same log lowers A. The writer is the
// row's reduced_by, which the scheduler sets.
func TestR5_AnotherProfileCannotLowerMine(t *testing.T) {
	withEngineLib(t)
	h, _ := scriptHarness(t)
	h.nodes(smallNode("a", 2, 15000))
	sv := h.c.view.(*scriptView)
	sv.facts["a"] = EngineNodeFacts{Name: "a", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}
	for _, n := range []string{"A", "B"} {
		p := h.scripted(n, sharedKeyScript)
		p.Engines = map[string]string{"llama": "b1"}
		p.TTL = ptrDur(0)
	}
	h.cfg.Defaults.MinHold = 0
	h.c.meas.persist = true
	h.viewChanged()
	reserved := func(name string) int64 {
		p := h.cfg.Profiles[name]
		pl, err := script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost, measures: h.c.measureSnapshot()}, script.Limits{})
		if err != nil {
			t.Fatalf("plan of %s: %v", name, err)
		}
		return pl.Roles[0].Needs.DeviceMiB
	}
	load := func(name string, model float64) {
		w := h.request(name)
		f := h.lastGeneric().LogFilter
		for _, s := range bufferLines([]string{"a"}, map[string]float64{"a": model}, func(string) string { return "Vulkan0" }) {
			f.Feed(s)
		}
		h.healthy(name)
		h.release(h.granted(w))
		h.unloadNow(name)
		h.advance(time.Minute)
		h.viewChanged()
	}
	writer := func() string {
		for id, e := range h.c.meas.rows {
			if id.Key == "shared-k" {
				return e.row.ReducedBy
			}
		}
		return ""
	}
	steps := []struct {
		who       string
		model     float64 // logged model buffer: + 700 KV + 300 compute
		a, b      int64   // then reserved by A and B
		wroteLast string
	}{
		{"B", 5500, 8000, 7500, "B"}, // B: 6500 logged, 500 below 7000: B lowered, A not
		{"B", 6600, 8600, 8600, "B"}, // B: 7600 logged, above: the raise counts for both
		{"A", 5500, 7500, 8000, "A"}, // A's own log lowers A; B is not lowered by A's mark
	}
	if a, b := reserved("A"), reserved("B"); a != 8000 || b != 8000 {
		t.Fatalf("before any load: A %d, B %d, want 8000", a, b)
	}
	for i, s := range steps {
		load(s.who, s.model)
		if a, b, w := reserved("A"), reserved("B"), writer(); a != s.a || b != s.b || w != s.wroteLast {
			t.Fatalf("after load %d (%s logs %.0f + 1000): A reserves %d, B %d, written by %q; want %d, %d, %q", i+1, s.who, s.model, a, b, w, s.a, s.b, s.wroteLast)
		}
	}
}

// checkpointScript is a one-node llama twin on key ckpt-k whose model's
// checkpoint size has no rule (unknown): its host term is the largest
// checkpoint logged, 4 per slot, counted. Its on_end is endFn.
func checkpointScript(endFn string) string {
	return `
load("@llama//llama.star", "LOG_MATCH", "host_memory_term", "load_log_on_end", "load_log_on_ready")

on_ready = load_log_on_ready
` + endFn + `

def plan(req, fleet):
    e = engine("llama")
    ck = {"family": "recurrent", "cell_mib": 0, "unknown": True}
    m = fleet.measured("ckpt-k", "a", e)
    term = host_memory_term({"parallel": 1}, {"ctx_checkpoints": 4, "count_host_memory": True}, ck, m, True)
    r = role("a", e, program = "serve", name = "host", serves = True, args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 1000 + term["counted_mib"]))
    return plan([r], api = "chat", log_match = LOG_MATCH, measure_key = "ckpt-k", reduce_args = {"ckpt": ck, "parallel": 1})
`
}

// Review 4a (third round): the learned checkpoint term is not lowered by
// another profile on the key. A logs a 50 MiB checkpoint and reserves
// 1000 + 4 x 50; B's hand-written on_end stores 0.01 MiB, which becomes
// the row's latest end result; A still reserves 1200, as A's own result
// stays (reduced_end_of), and A's next on_end merges from it. B is raised
// by A's (it may raise).
func TestR5_AnotherProfileCannotLowerMyCheckpoints(t *testing.T) {
	withEngineLib(t)
	h, _ := scriptHarness(t)
	h.nodes(smallNode("a", 2, 15000))
	sv := h.c.view.(*scriptView)
	sv.facts["a"] = EngineNodeFacts{Name: "a", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}
	for n, end := range map[string]string{
		"A": "on_end = load_log_on_end",
		"B": "def on_end(lines, need, info):\n    return {\"v\": 1, \"host_mem\": {\"largest_checkpoint_mib\": 0.01}}",
	} {
		p := h.scripted(n, checkpointScript(end))
		p.Engines = map[string]string{"llama": "b1"}
		p.TTL = ptrDur(0)
	}
	h.cfg.Defaults.MinHold = 0
	h.c.meas.persist = true
	h.viewChanged()
	reserved := func(name string) int64 {
		p := h.cfg.Profiles[name]
		pl, err := script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost, measures: h.c.measureSnapshot()}, script.Limits{})
		if err != nil {
			t.Fatalf("plan of %s: %v", name, err)
		}
		return pl.Roles[0].Needs.DeviceMiB
	}
	load := func(name string, after ...string) {
		w := h.request(name)
		f := h.lastGeneric().LogFilter
		h.healthy(name)
		for _, l := range after {
			f.Feed(l)
		}
		h.release(h.granted(w))
		h.unloadNow(name)
		h.advance(time.Minute)
		h.viewChanged()
	}
	endBy := func() string {
		for id, e := range h.c.meas.rows {
			if id.Key == "ckpt-k" {
				return e.row.ReducedEndBy
			}
		}
		return ""
	}
	if a := reserved("A"); a != 1000 {
		t.Fatalf("before any load A reserves %d, want 1000", a)
	}
	load("A", "1.00.000.000 I slot update_slots: id  0 | task 0 | created context checkpoint 1 of 4 (pos_min = 0, pos_max = 99, n_tokens = 100, size = 50.000 MiB)")
	if a, w := reserved("A"), endBy(); a != 1200 || w != "A" {
		t.Fatalf("after A's load: A reserves %d (end by %q), want 1200 by A", a, w)
	}
	load("B")
	if a, b, w := reserved("A"), reserved("B"), endBy(); a != 1200 || b != 1200 || w != "B" {
		t.Fatalf("after B stored 0.01 MiB: A reserves %d, B %d (end by %q); want 1200, 1200 by B", a, b, w)
	}
	// A's next on_end, with no checkpoint logged, merges from the largest
	// stored, not from B's latest: A's own result stays 50
	load("A")
	if a, w := reserved("A"), endBy(); a != 1200 || w != "A" {
		t.Fatalf("after A's next load: A reserves %d (end by %q), want 1200 by A", a, w)
	}
}

// Review 4-4 (fourth round): eviction never lowers. A learns 50 MiB; four
// hand-written profiles on the key store 0.01 each, so A's own result
// gives way in reduced_end_of (at most 4 profiles); the row's floor keeps
// A's largest and A still reserves 1000 + 4 x 50.
func TestR5_FiveWritersCannotLowerMyCheckpoints(t *testing.T) {
	withEngineLib(t)
	h, _ := scriptHarness(t)
	h.nodes(smallNode("a", 2, 15000))
	sv := h.c.view.(*scriptView)
	sv.facts["a"] = EngineNodeFacts{Name: "a", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}
	low := "def on_end(lines, need, info):\n    return {\"v\": 1, \"host_mem\": {\"largest_checkpoint_mib\": 0.01}}"
	names := []string{"A", "B1", "B2", "B3", "B4"}
	for _, n := range names {
		end := low
		if n == "A" {
			end = "on_end = load_log_on_end"
		}
		p := h.scripted(n, checkpointScript(end))
		p.Engines = map[string]string{"llama": "b1"}
		p.TTL = ptrDur(0)
	}
	h.cfg.Defaults.MinHold = 0
	h.c.meas.persist = true
	h.viewChanged()
	reserved := func(name string) int64 {
		p := h.cfg.Profiles[name]
		pl, err := script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost, measures: h.c.measureSnapshot()}, script.Limits{})
		if err != nil {
			t.Fatalf("plan of %s: %v", name, err)
		}
		return pl.Roles[0].Needs.DeviceMiB
	}
	load := func(name string, after ...string) {
		w := h.request(name)
		f := h.lastGeneric().LogFilter
		h.healthy(name)
		for _, l := range after {
			f.Feed(l)
		}
		h.release(h.granted(w))
		h.unloadNow(name)
		h.advance(time.Minute)
		h.viewChanged()
	}
	load("A", "1.00.000.000 I slot update_slots: id  0 | task 0 | created context checkpoint 1 of 4 (pos_min = 0, pos_max = 99, n_tokens = 100, size = 50.000 MiB)")
	for _, n := range names[1:] {
		load(n)
	}
	var writers []string
	for id, e := range h.c.meas.rows {
		if id.Key == "ckpt-k" {
			for _, of := range e.row.EndOf {
				writers = append(writers, of.Profile)
			}
		}
	}
	if len(writers) != 4 || slices.Contains(writers, "A") {
		t.Fatalf("own results kept for %v, want B1..B4 (A's gave way)", writers)
	}
	if a := reserved("A"); a != 1200 {
		t.Fatalf("after four other writers A reserves %d, want 1200 (the floor)", a)
	}
	// the floor is shown where a reset is decided (GET /api/measurements)
	if doc := h.c.measurements("ckpt-k", 10); len(doc.Rows) != 1 || doc.Rows[0].EndFloor != `{"llama_largest_checkpoint_mib":50}` {
		t.Fatalf("measurements view %+v", doc.Rows)
	}
}
