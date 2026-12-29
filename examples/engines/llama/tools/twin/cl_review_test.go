package main

import (
	"strings"
	"testing"
)

// The tests of PR #91's first review round (twin-cl-prereview.md), one
// per item.

// S4: the export and the settings are read at one revision. An edit
// between the two reads makes the tool read both again; a configuration
// that keeps moving fails the read.
func TestSettingsAreReadAtTheExportsRevision(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	f.bumpOnSettings = 1
	code, out, errs := tool(t, "plan", "--api", url, "--profiles", "alpha")
	if code != 0 {
		t.Fatalf("an edit between the reads: exit %d %s", code, errs)
	}
	if res := decode[PlanOut](t, out); res.Revision != f.revision {
		t.Fatalf("the plans say revision %d, the settings read were of %d", res.Revision, f.revision)
	}
	f.bumpOnSettings = 3 // configReads
	code, _, errs = tool(t, "plan", "--api", url, "--profiles", "alpha")
	if code == 0 || !strings.Contains(errs, "the configuration moved while it was read") {
		t.Fatalf("a configuration that keeps moving: exit %d %s", code, errs)
	}
}

// M2: single.star runs on engine_settings.llama laid over its CL table
// (the library's cluster_settings), so the table compared with the
// settings is that effective one. An engine setting that turns the fill
// reserve off over a cluster setting of 8 fails plan and refuses make; one
// that agrees with the settings fails nothing; one of the wrong type, which
// the library refuses at load, fails plan.
func TestTheEffectiveTableIsCompared(t *testing.T) {
	for _, c := range []struct {
		name    string
		cluster int
		engine  map[string]any
		field   string // "": plan equal
	}{
		{"the engine's reserve 0 over the cluster's 8", 8, map[string]any{"fill_reserve_kib_per_token": 0}, "script CL fill_reserve_kib_per_token (engine_settings.llama"},
		{"the engine's reserve 8 over the cluster's 0", 0, map[string]any{"fill_reserve_kib_per_token": 8}, "script CL fill_reserve_kib_per_token (engine_settings.llama"},
		{"the engine's value is the cluster's", 8, map[string]any{"fill_reserve_kib_per_token": 8}, ""},
		{"an engine key the table lacks", 8, map[string]any{"some_other_key": 1}, ""},
		{"the wrong type", 8, map[string]any{"fill_reserve_kib_per_token": "8"}, "script CL fill_reserve_kib_per_token (engine_settings.llama"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			f.settings["fill_reserve_kib_per_token"] = c.cluster
			if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
				t.Fatal(errs)
			}
			f.engineSettings = map[string]map[string]any{"llama": c.engine}
			code, out, _ := tool(t, "plan", "--api", url, "--profiles", "alpha")
			res := decode[PlanOut](t, out)
			if c.field == "" {
				if code != 0 || !res.Equal {
					t.Fatalf("exit %d %+v", code, res.Profiles[0].Differences)
				}
				return
			}
			if code != 1 || res.Equal || !strings.HasPrefix(res.Profiles[0].Differences[0].Field, c.field) {
				t.Fatalf("exit %d %+v", code, res.Profiles[0].Differences)
			}
			// make refuses a twin that would run on other values than the
			// settings
			delete(f.profiles, "alpha--script")
			code, out, _ = tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1")
			if mo := decode[MakeOut](t, out); code == 0 || mo.Profiles[0].Action != "refused" || !strings.Contains(mo.Profiles[0].Refused, "engine_settings.llama") {
				t.Fatalf("make: exit %d %+v", code, mo.Profiles)
			}
		})
	}
}

// M2, swap's recheck: a record made while the engine settings agreed does
// not carry a twin over an engine setting laid over its table since, in
// either direction.
func TestSwapRechecksTheEffectiveTable(t *testing.T) {
	for _, c := range []struct{ cluster, engine int }{{8, 0}, {0, 8}} {
		f, url := fleet(t)
		f.settings["fill_reserve_kib_per_token"] = c.cluster
		rec := proven(t, f, url, operatorPass...)
		f.engineSettings = map[string]map[string]any{"llama": {"fill_reserve_kib_per_token": c.engine}}
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "script CL fill_reserve_kib_per_token (engine_settings.llama") || f.profiles["alpha--llama"] != nil {
			t.Fatalf("cluster %d, engine %d: exit %d %s", c.cluster, c.engine, code, errs)
		}
	}
}
