package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// R4 must not change anything for today's kind llama loads hosted on the
// scheduler's machine (host: server). This golden was written on the R3
// tip, before any R4 code: the dry plans (PlanReport, HostRoom included)
// of the hostbudget fleet's profiles in several memory situations, and the
// local launch (argv, port, health path) each started load gets.
// POTLUCK_UPDATE_GOLDEN=1 rewrites it, only for an intended change.
func TestServerHostGolden(t *testing.T) {
	out := map[string]any{}
	plans := func(name string, h *harness) {
		m := map[string]any{}
		for _, p := range budgetProfiles {
			m[p] = h.c.dryPlan(p)
		}
		out[name+" | plans"] = m
	}
	launches := func(name string, h *harness) {
		var ls []map[string]any
		for _, ch := range h.launcher.all() {
			ls = append(ls, map[string]any{"port": ch.port, "argv": ch.argv, "health": ch.health})
		}
		if len(ls) == 0 {
			t.Fatalf("%s: no local launch recorded", name)
		}
		out[name+" | launches"] = ls
	}

	h := budgetFleet(t, 15400)
	plans("idle, counted", h)
	off := budgetFleet(t, 15400)
	off.cfg.Defaults.CountHostMemory = false
	plans("idle, not counted", off)
	plans("unknown memory", budgetFleet(t, 0))
	plans("never fits", budgetFleet(t, 9000))

	h = budgetFleet(t, 15400)
	loadIdle(h, gemmaA, 15400)
	plans("one loaded, idle", h)
	h.memProcs(15400, 32000, map[string]int{gemmaA: 900})
	plans("one loaded, growth read", h)
	w := h.request(gemmaB)
	h.healthy(gemmaB)
	h.release(h.granted(w))
	plans("second loaded after evict", h)
	launches("one loaded then the second", h)

	h = budgetFleet(t, 15400)
	g := h.ready(gemmaA)
	h.advance(2 * time.Minute)
	h.memAvailable(15400)
	plans("one loaded, busy", h)
	h.release(g)
	h.ready(qwen)
	h.ready(plain)
	launches("three loads", h)
	plans("three loaded", h)

	got, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "serverhost.golden.json")
	if os.Getenv("POTLUCK_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got)+"\n" {
		t.Fatalf("the host: server plans or launches changed (%d sections); POTLUCK_UPDATE_GOLDEN=1 rewrites only for an intended change", len(out))
	}
}
