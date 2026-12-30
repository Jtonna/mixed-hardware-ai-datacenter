package scheduler

import (
	"reflect"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// Per-cycle peaks, collected only (peakcycle.go).

func unloadEvents(h *harness) []history.Event {
	var out []history.Event
	for _, e := range h.histLog {
		if e.Type == history.TInstanceUnloaded {
			out = append(out, e)
		}
	}
	return out
}

func cyclePeaksOf(t *testing.T, e history.Event) []map[string]any {
	t.Helper()
	ps, ok := e.Data["cycle_peaks"].([]map[string]any)
	if !ok {
		t.Fatalf("no cycle_peaks in %+v", e.Data)
	}
	return ps
}

// loadCycle loads m on node a, lets the node give up gave MiB, and ends the
// load normally (an unload) or abnormally (the engine exits).
func loadCycle(h *harness, gave int, normal bool) {
	h.t.Helper()
	h.request("m")
	h.healthy("m")
	h.view.modify("a", func(n *core.Node) { n.FreeMiB -= gave })
	h.viewChanged()
	if normal {
		h.step(evUnload{profile: "m", force: true})
	} else {
		h.exit("m", 1)
		h.viewChanged()
	}
	h.advance(time.Minute)
	h.view.modify("a", func(n *core.Node) { n.FreeMiB += gave })
	h.viewChanged()
}

// Every cycle's peak goes into its instanceUnloaded event, with the
// profile's shape and whether the cycle ended normally: the event keeps the
// spread a stored peak loses (a normal cycle replaces it).
func TestPeakCycles_UnloadEventCarriesEveryScriptCyclePeak(t *testing.T) {
	h := fleetHarness(t).nodes(psNode("a", 2, 12400))
	p := h.placed("m", 8000, func(p *core.Profile) { p.Ctx = 65536 })
	loadCycle(h, 9500, true)
	loadCycle(h, 8900, false)
	loadCycle(h, 8700, true)
	evs := unloadEvents(h)
	if len(evs) != 3 {
		t.Fatalf("%d unload events", len(evs))
	}
	for i, want := range []struct {
		peak   int
		normal bool
	}{{9500, true}, {8900, false}, {8700, true}} {
		e := evs[i]
		if e.Data["shape"] != shapeOf(p) || e.Data["ended_normally"] != want.normal {
			t.Fatalf("cycle %d: %+v", i, e.Data)
		}
		ps := cyclePeaksOf(t, e)
		if len(ps) != 1 || ps[0]["node_id"] != "a" || ps[0]["node"] != "a" || ps[0]["peak_mib"] != want.peak || ps[0]["no_peak"] != nil {
			t.Fatalf("cycle %d: %+v", i, ps)
		}
	}
}

// A node without a free-memory reading in the cycle says so instead of 0.
func TestPeakCycles_NoReadingSaysSo(t *testing.T) {
	for _, atStart := range []bool{true, false} {
		h := fleetHarness(t).nodes(psNode("a", 2, 12400))
		h.placed("m", 8000)
		h.request("m")
		if atStart {
			delete(h.inst("m").baseFree, "a")
		} else {
			h.view.modify("a", func(n *core.Node) { n.FreeUnknown = true })
			h.viewChanged()
		}
		h.healthy("m")
		h.viewChanged()
		h.step(evUnload{profile: "m", force: true})
		evs := unloadEvents(h)
		if len(evs) != 1 {
			t.Fatalf("%d unload events", len(evs))
		}
		ps := cyclePeaksOf(t, evs[0])
		want := noPeakLoaded
		if atStart {
			want = noPeakAtStart
		}
		if v, ok := ps[0]["peak_mib"]; !ok || v != nil || ps[0]["no_peak"] != want {
			t.Fatalf("at start %v: %+v", atStart, ps)
		}
	}
}

// The flip list: nothing reads the per-cycle figures for placement. The
// same cycles run twice, once with the cycle's peaks recorded and once with
// none (no reading reached the instance); every plan of every profile is
// identical while the instance is loaded and after every cycle.
func TestPeakCycles_FlipListByEveryRow(t *testing.T) {
	type snap struct {
		plans  []map[string]PlanReport // while loaded, each cycle, and at the end
		events []history.Event
	}
	run := func(t *testing.T, record bool) snap {
		h := fleetHarness(t).nodes(psNode("a", 2, 12400), psNode("b", 4, 12400))
		h.placed("m", 8000, onNodes("a"), func(p *core.Profile) { p.Ctx = 65536 })
		h.placed("other", 6000, onNodes("a", "b"), func(p *core.Profile) { p.TTL = ptrDur(0) })
		h.placed("free", 5000, func(p *core.Profile) { p.TTL = ptrDur(0) })
		h.placed("onb", 3000, onNodes("b"))
		h.viewChanged()
		plans := func() map[string]PlanReport {
			out := map[string]PlanReport{}
			for name := range h.cfg.Profiles {
				out[name] = h.plan(name)
			}
			return out
		}
		var s snap
		for i, gave := range []int{9500, 8900, 8700} {
			h.request("m")
			h.healthy("m")
			h.view.modify("a", func(n *core.Node) { n.FreeMiB -= gave })
			h.viewChanged()
			if !record {
				h.inst("m").cyclePeak = nil // as if no reading had reached it
			}
			s.plans = append(s.plans, plans())
			if !record {
				// and none reaches it before the cycle ends (taken after
				// the plans: the base also feeds the node's measured use)
				delete(h.inst("m").baseFree, "a")
			}
			if i == 1 {
				h.exit("m", 1)
				h.viewChanged()
			} else {
				h.step(evUnload{profile: "m", force: true})
			}
			h.advance(time.Minute)
			h.view.modify("a", func(n *core.Node) { n.FreeMiB += gave })
			h.viewChanged()
		}
		s.plans = append(s.plans, plans())
		s.events = unloadEvents(h)
		return s
	}
	with, without := run(t, true), run(t, false)
	if len(with.events) != 3 || len(without.events) != 3 {
		t.Fatalf("events %d and %d", len(with.events), len(without.events))
	}
	for i := range with.events {
		w, wo := cyclePeaksOf(t, with.events[i])[0], cyclePeaksOf(t, without.events[i])[0]
		if w["peak_mib"] == nil || wo["peak_mib"] != nil {
			t.Fatalf("cycle %d: recorded %+v, not recorded %+v", i, w, wo)
		}
	}
	for i := range without.plans {
		for name, want := range without.plans[i] {
			if g := with.plans[i][name]; !reflect.DeepEqual(g, want) {
				t.Errorf("point %d: %s differs with cycle peaks recorded:\n%+v\n%+v", i, name, g, want)
			}
		}
	}
}
