package scheduler

import (
	"context"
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
	withLlamaLib(t)
	h, _ := scriptHarness(t)
	h.nodes(ps5("a", 2, 15000))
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
		for _, s := range logLines([]string{"a"}, map[string]float64{"a": model}, func(string) string { return "Vulkan0" }) {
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
