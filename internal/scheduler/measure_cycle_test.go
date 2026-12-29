package scheduler

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
)

// cycle_peak_mib follows the rule the scheduler keeps a llama profile's
// peaks by (reserve.go endPeakCycle, agents.go raiseNeedOnKill): a normal
// end sets it, another end only raises it, a memory kill clears it.

// cycleMeasured loads s, lets its node give up gave, and ends it: "normal"
// (an unload), "crash" (exit 1) or "oom" (a memory kill of the role).
func cycleMeasured(h *harness, gave int, end string) {
	h.t.Helper()
	g := loadMeasured(h, "x = 1")
	h.view.modify("a", func(n *core.Node) { n.FreeMiB -= gave })
	h.viewChanged()
	h.release(g)
	in := h.inst("s")
	switch end {
	case "normal":
		h.unloadNow("s")
	case "crash":
		h.exitChild(in.iid, instance.ExitStatus{Code: 1})
		h.step(evViewChanged{})
	case "oom":
		h.exitChild(in.iid, instance.ExitStatus{Code: -1, Signal: "KILL", Reason: string(agentproto.ExitOOMKill) + ": killed"})
		h.step(evViewChanged{})
	}
	h.advance(time.Minute)
	h.view.modify("a", func(n *core.Node) { n.FreeMiB += gave })
	h.viewChanged()
}

func TestMeasure_CyclePeakFollowsTheSchedulersRule(t *testing.T) {
	h := measureHarness(t)
	for _, c := range []struct {
		gave      int
		end       string
		cycle, hi int
	}{
		{9000, "normal", 9000, 9000},
		{8000, "normal", 8000, 9000}, // a normal cycle replaces it
		{9800, "crash", 9800, 9800},  // another end only raises it
		{7000, "crash", 9800, 9800},
		{7500, "normal", 7500, 9800},
		{8800, "oom", 0, 9800}, // a memory kill clears it; the killed cycle adds none
		{6000, "normal", 6000, 9800},
	} {
		cycleMeasured(h, c.gave, c.end)
		r := measuredRow(t, h, measuredID)
		if r.CyclePeakMiB != c.cycle || r.PeakMiB != c.hi {
			t.Fatalf("after %d %s: cycle peak %d, peak %d; want %d, %d", c.gave, c.end, r.CyclePeakMiB, r.PeakMiB, c.cycle, c.hi)
		}
	}
	if !strings.Contains(string(measuredRow(t, h, measuredID).ScriptDoc()), `"cycle_peak_mib":6000`) {
		t.Fatal("not in the script's view")
	}
}

// A new build whose programs differ starts with the peaks of the key's
// row of the old build (peaks_from), as the scheduler keeps its own
// across builds; the log result and the kills start empty.
func TestMeasure_PeaksCarryOverABuildChange(t *testing.T) {
	withFakeB2(t)
	h := measureHarness(t)
	h.cfg.Profiles["s"].Engines = map[string]string{"fake": "b1"}
	cycleMeasured(h, 9000, "normal")
	h.c.putMeasure(func() measure.Row {
		r := measuredRow(t, h, measuredID)
		r.Kills = []measure.Kill{{Reason: "oom_kill", At: time.Unix(1, 0), Need: measure.Need{DeviceMiB: 4000}}}
		return r
	}())
	h.editProfile("s", func(p *core.Profile) { p.Engines["fake"] = "b2" })
	// before any b2 load the plan reads the b1 peaks
	w := h.request("s")
	if n := h.lastGeneric().Spec.ExpectMiB; n != 9000 {
		t.Fatalf("the first b2 load expects %d MiB, want the b1 peak 9000", n)
	}
	h.healthy("s")
	h.release(h.granted(w))
	b2 := measuredID
	b2.Digest = "files:d2"
	r := measuredRow(t, h, b2)
	if r.PeakMiB != 9000 || r.CyclePeakMiB != 9000 || r.PeaksFrom != "files:d1" || r.Build != "b2" || len(r.Kills) != 0 {
		t.Fatalf("b2 row %+v", r)
	}
}

// Review M6: a re-pin to a build of the same programs (a library-only
// release under a new name) reads and writes the same row: nothing
// learned is lost, the kills included.
func TestMeasure_LibraryOnlyRepinKeepsTheRow(t *testing.T) {
	old := testScriptHost.engines
	eng := maps.Clone(old)
	b1 := eng["fake/b1"]
	lib := b1
	lib.Build, lib.Lib = "b1-lib7777777", map[string][]byte{"x.star": []byte("X = 1\n")}
	eng["fake/"+lib.Build] = lib
	testScriptHost.engines = eng
	t.Cleanup(func() { testScriptHost.engines = old })

	h := measureHarness(t)
	h.cfg.Profiles["s"].Engines = map[string]string{"fake": "b1"}
	cycleMeasured(h, 9000, "normal")
	h.c.putMeasure(func() measure.Row {
		r := measuredRow(t, h, measuredID)
		r.Kills = []measure.Kill{{Reason: "oom_kill", At: time.Unix(1, 0), Need: measure.Need{DeviceMiB: 4000}}}
		return r
	}())
	h.editProfile("s", func(p *core.Profile) { p.Engines["fake"] = lib.Build })
	w := h.request("s")
	if n := h.lastGeneric().Spec.ExpectMiB; n != 9000 {
		t.Fatalf("the first load of the new build expects %d MiB, want the learned 9000", n)
	}
	h.healthy("s")
	h.release(h.granted(w))
	r := measuredRow(t, h, measuredID)
	if r.Loads != 2 || len(r.Kills) != 1 || r.Build != lib.Build || r.PeaksFrom != "" {
		t.Fatalf("row after the re-pin %+v", r)
	}
	n := 0
	for id := range h.c.meas.rows {
		if id.Key == measuredID.Key {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d rows for the key, want the one", n)
	}
}
