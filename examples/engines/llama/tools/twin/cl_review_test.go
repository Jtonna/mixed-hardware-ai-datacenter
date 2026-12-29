package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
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

// S5: the script make stores is, byte for byte, what cltable.ForTwin gives
// (the function the scheduler's made-twin differential makes its twins
// with), for both scripts, and its table holds every setting the script
// reads. A writer or a list of keys of make's own would differ here.
func TestMakeStoresWhatForTwinWrites(t *testing.T) {
	f, url := splitFleet(t)
	for k, v := range map[string]any{"fill_reserve_kib_per_token": 8, "ctx_checkpoints": 7, "checkpoint_near_min_step": 11, "ctx_checkpoints_device": 3,
		"node_host_cache_ram_mib": 5, "cache_ram_mib": 9, "host_no_mmap": true, "host_device_first": true} {
		if fmt.Sprint(f.settings[k]) == fmt.Sprint(v) {
			t.Fatalf("%s is %v already: want a value unlike the default", k, v)
		}
		f.settings[k] = v
	}
	settings := canon(f.settings).(map[string]any)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha,beta", "--build", "b1", "--n-layer", "beta=64", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	for name, src := range map[string]string{"alpha--script": profiles.Single, "beta--script": profiles.Split} {
		want, err := cltable.ForTwin(src, lib.Llama, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := str(f.profiles[name]["script"])
		if got != want {
			t.Errorf("%s: make did not store what ForTwin writes", name)
		}
		tb, err := cltable.Parse(got)
		if err != nil || len(tb) < 7 {
			t.Fatalf("%s: table %v %v", name, tb, err)
		}
		for _, e := range tb {
			if fmt.Sprint(e.Value) != fmt.Sprint(settings[e.Key]) {
				t.Errorf("%s: %s = %v, the setting is %v", name, e.Key, e.Value, settings[e.Key])
			}
		}
	}
}

// S3: compare and record check the twin's table against the settings now,
// not only as of the capture. The captures here were made while the twin
// ran on the settings; then a setting changes, on the cluster or in
// engine_settings.llama, in either direction.
func TestCompareAndRecordCheckTheSettingsNow(t *testing.T) {
	for _, c := range []struct {
		name    string
		cluster int
		edit    func(f *fakeAPI)
	}{
		{"the cluster's reserve turned off", 8, func(f *fakeAPI) { f.settings["fill_reserve_kib_per_token"] = 0 }},
		{"the cluster's reserve turned on", 0, func(f *fakeAPI) { f.settings["fill_reserve_kib_per_token"] = 8 }},
		{"the engine's reserve 0 laid over 8", 8, func(f *fakeAPI) {
			f.engineSettings = map[string]map[string]any{"llama": {"fill_reserve_kib_per_token": 0}}
		}},
		{"the engine's reserve 8 laid over 0", 0, func(f *fakeAPI) {
			f.engineSettings = map[string]map[string]any{"llama": {"fill_reserve_kib_per_token": 8}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			f.settings["fill_reserve_kib_per_token"] = c.cluster
			m := measured(t, url, "")
			if code, r, errs := m.record(t, url); code != 0 || !r.Pass {
				t.Fatalf("as made: exit %d, pass %v: %s", code, r.Pass, errs)
			}
			c.edit(f)
			f.revision++
			code, out, errs := tool(t, "compare", "--api", url, "--a", filepath.Join(m.dir, "a.cap"), "--b", filepath.Join(m.dir, "b.cap"))
			if res := decode[CompareOut](t, out); code != 1 || res.Result != "differ" || !strings.Contains(strings.Join(res.Differences, "; "), "alpha--script: CL fill_reserve_kib_per_token now: ") {
				t.Fatalf("compare: exit %d %+v %s", code, res, errs)
			}
			// with every input made before the change, and with the plan alone
			code, _, errs = m.record(t, url)
			if code != 1 || !strings.Contains(errs, "alpha--script does not run on the settings now") {
				t.Fatalf("record: exit %d %s", code, errs)
			}
			code, _, errs = tool(t, "record", "--api", url, "--file", filepath.Join(m.dir, "p.jsonl"), "--profile", "alpha", "--plan", m.plan)
			if code != 1 || !strings.Contains(errs, "alpha--script does not run on the settings now") {
				t.Fatalf("record of the plan: exit %d %s", code, errs)
			}
		})
	}
}

// S3: a twin's capture that carries no check (made by an older tool) is a
// difference in compare, whatever its source; P's capture (kind llama)
// carries none and needs none.
func TestCompareFailsOnATwinCaptureWithoutACheck(t *testing.T) {
	f, url := fleet(t)
	m := measured(t, url, "")
	ca, cb := filepath.Join(m.dir, "a.cap"), filepath.Join(m.dir, "b.cap")
	old, err := readCapture(cb)
	if err != nil {
		t.Fatal(err)
	}
	old.CL = nil
	node := *old
	node.Kind = "node"
	for name, x := range map[string]*Capture{"from the status": old, "from the nodes": &node} {
		file := filepath.Join(m.dir, "old.cap")
		writeJSON(t, file, x)
		code, out, _ := tool(t, "compare", "--api", url, "--a", ca, "--b", file)
		res := decode[CompareOut](t, out)
		if code != 1 || res.Result != "differ" || len(res.Differences) != 1 || !strings.Contains(res.Differences[0], "alpha--script: the capture carries no check of its CL table") {
			t.Errorf("%s: exit %d %+v", name, code, res)
		}
		// record compares the captures again without the configuration
		if res := compareCaptures(&Capture{Profile: "alpha"}, x); !slices.Contains(res.Differences, "alpha--script: "+noCLCheck) {
			t.Errorf("%s, the captures alone: %+v", name, res.Differences)
		}
	}
	// after a swap the script is P: its node capture names neither the kind
	// nor the twin, and the configuration tells
	f.profiles["alpha"] = f.profiles["alpha--script"]
	p := node
	p.Profile = "alpha"
	file := filepath.Join(m.dir, "p.cap")
	writeJSON(t, file, &p)
	code, out, _ := tool(t, "compare", "--api", url, "--a", file, "--b", cb)
	if res := decode[CompareOut](t, out); code != 1 || !slices.Contains(res.Differences, "alpha: "+noCLCheck) {
		t.Errorf("a swapped P: exit %d %+v", code, res)
	}
}

// M1: the tool reads the settings a twin needs from its own copy of
// llama.star, so every command that relies on that refuses while the build
// a twin pins carries another one, naming both digests: here one byte more.
// unswap, the way back, goes ahead.
func TestAnotherLibraryInThePinnedBuildIsRefused(t *testing.T) {
	other := lib.Llama + "\n"
	theirs, ours := sha(other), sha(lib.Llama)
	refused := func(t *testing.T, what string, code int, out, errs string) {
		t.Helper()
		for _, want := range []string{"llama build b1 carries lib/llama.star sha256 " + theirs, "sha256 " + ours} {
			if code != 1 || !strings.Contains(errs, want) {
				t.Errorf("%s: exit %d, want 1 saying %q: %s", what, code, want, errs)
			}
		}
	}
	f, url := fleet(t)
	f.libs["b1"] = other
	code, out, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply")
	refused(t, "make", code, out, errs)
	if f.imports != 0 {
		t.Fatal("make imported")
	}

	delete(f.libs, "b1")
	rec := proven(t, f, url, operatorPass...)
	m := measured(t, url, "")
	f.libs["b1"] = other
	imports := f.imports
	for _, args := range [][]string{
		{"make", "--profiles", "alpha", "--build", "b1"},
		{"make", "--refresh", "--profiles", "alpha", "--build", "b1", "--apply"},
		{"plan", "--profiles", "alpha"},
		{"compare", "--a", filepath.Join(m.dir, "a.cap"), "--b", filepath.Join(m.dir, "b.cap")},
		{"swap", "--profiles", "alpha", "--record", rec, "--apply"},
		{"record", "--file", filepath.Join(m.dir, "r.jsonl"), "--profile", "alpha", "--plan", m.plan},
	} {
		code, out, errs := tool(t, append(args[:1:1], append([]string{"--api", url}, args[1:]...)...)...)
		refused(t, strings.Join(args[:2], " "), code, out, errs)
	}
	if f.imports != imports {
		t.Fatal("a refused command imported")
	}
	// a capture made meanwhile records that it could not be checked
	f.insts["alpha--script"] = f.instance("alpha--script", twinCmd)
	file := filepath.Join(m.dir, "late.cap")
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha--script", "--out", file); code != 0 {
		t.Fatal(errs)
	}
	delete(f.insts, "alpha--script")
	if late, err := readCapture(file); err != nil || late.CL == nil || !strings.Contains(late.CL.Error, theirs) {
		t.Errorf("a capture under another library: %+v %v", late.CL, err)
	}

	// swapped while the libraries agreed: the way back is open
	delete(f.libs, "b1")
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"); code != 0 {
		t.Fatal(errs)
	}
	f.libs["b1"] = other
	f.plans["alpha--llama"], f.plans["alpha"] = goPlan(), twinPlan("b1")
	code, out, errs = tool(t, "unswap", "--api", url, "--profiles", "alpha", "--apply")
	if code != 0 || !strings.Contains(out, "plan comparison not run: ") || !strings.Contains(out, theirs) {
		t.Fatalf("unswap: exit %d %s %s", code, errs, out)
	}
}

// M1: the build checked is the one the twin launches: its pin, else the
// old build option, else the active build; a build the store does not have
// is refused.
func TestTheLibraryCheckedIsTheLaunchBuilds(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI, twin map[string]any)
		says string
	}{
		{"the pin", func(f *fakeAPI, _ map[string]any) { f.active = "b2" }, ""},
		{"the build option", func(f *fakeAPI, tw map[string]any) {
			delete(tw, "engines")
			obj(tw["options"])["build"] = "b2"
		}, "llama build b2 carries"},
		{"the active build", func(f *fakeAPI, tw map[string]any) {
			delete(tw, "engines")
			f.active = "b2"
		}, "llama build b2 carries"},
		{"no build", func(f *fakeAPI, tw map[string]any) {
			delete(tw, "engines")
			f.active = ""
		}, "no llama build"},
		{"a build not in the store", func(f *fakeAPI, tw map[string]any) { delete(f.llama, "b1") }, "llama build b1 is not in the engine store"},
		{"a build without the library", func(f *fakeAPI, tw map[string]any) { f.libs["b1"] = "" }, "llama build b1 carries no lib/llama.star"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
				t.Fatal(errs)
			}
			f.libs["b2"] = lib.Llama + "#"
			c.edit(f, f.profiles["alpha--script"])
			code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha")
			if c.says == "" && code != 0 || c.says != "" && (code != 1 || !strings.Contains(errs, c.says)) {
				t.Fatalf("exit %d, want %q: %s", code, c.says, errs)
			}
		})
	}
}

// The one added route is one build of the llama engine, read only: nothing
// under it, beside it or above it.
func TestTheEngineBuildRouteMatchesOneBuild(t *testing.T) {
	if !allowed("GET", "/api/engines/llama/b1-lib0a1b2c3") {
		t.Error("the route is refused")
	}
	for _, r := range [][2]string{{"DELETE", "/api/engines/llama/b1"}, {"POST", "/api/engines/llama/b1"}, {"GET", "/api/engines/sdcpp/b1"},
		{"GET", "/api/engines/llama/"}, {"GET", "/api/engines/llama"}, {"GET", "/api/engines/llama/b1/activate"}, {"GET", "/api/engines/llama/.."},
		{"GET", "/api/engines/llama/."}, {"GET", "/api/engines/llama/b1?x=1"}, {"GET", "/api/engines/llama/b1#x"}, {"GET", "/api/engines/llama/{build}"}} {
		if allowed(r[0], r[1]) {
			t.Errorf("%s %s is allowed", r[0], r[1])
		}
	}
}

// S2: split.star has no code that follows observed peaks, so a split twin
// is not swapped while the fill reserve is on, on the cluster or in
// engine_settings.llama, whatever the nodes' memory, and no flag lifts
// that. With the reserve off it swaps as before; a single.star twin, which
// follows the peaks, swaps with it on.
func TestSwapRefusesASplitTwinWhileTheFillReserveIsOn(t *testing.T) {
	const says = "split.star does not follow observed peaks"
	for _, c := range []struct {
		name    string
		profile string
		cluster any
		engine  map[string]any
		shared  bool
		accept  bool
		says    string // "": swapped
	}{
		{"the reserve on", "beta", 8, nil, false, false, says},
		{"the reserve on, static needs accepted", "beta", 8, nil, true, true, says},
		{"on in the engine settings only", "beta", 0, map[string]any{"fill_reserve_kib_per_token": 8}, false, true, says},
		{"off in the engine settings, on for Go", "beta", 8, map[string]any{"fill_reserve_kib_per_token": 0}, false, true, says},
		{"an engine value that is no number", "beta", 0, map[string]any{"fill_reserve_kib_per_token": "0"}, false, true, "is not a whole number"},
		{"the reserve off", "beta", 0, nil, false, false, ""},
		{"the reserve off, shared memory, accepted", "beta", 0, nil, true, true, ""},
		{"the reserve off, shared memory, not accepted", "beta", 0, nil, true, false, "static needs"},
		{"a single.star twin, the reserve on", "alpha", 8, nil, false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := splitFleet(t)
			for _, r := range list(obj(f.plans["beta"]["memory"])["nodes"]) {
				obj(r)["shared"] = c.shared
			}
			f.settings["fill_reserve_kib_per_token"] = c.cluster
			args := []string{"make", "--api", url, "--profiles", c.profile, "--build", "b1", "--apply"}
			if c.profile == "beta" {
				args = append(args, "--n-layer", "beta=64")
			}
			if code, _, errs := tool(t, args...); code != 0 {
				t.Fatal(errs)
			}
			if c.engine != nil {
				f.engineSettings = map[string]map[string]any{"llama": c.engine}
			}
			rec := filepath.Join(t.TempDir(), "r.jsonl")
			r := Record{Format: recordFormat, Profile: c.profile, Pass: true, ProfileSHA256: bodyHash(f.profiles[c.profile]), TwinSHA256: bodyHash(f.profiles[c.profile+TwinSuffix])}
			if err := appendRecord(rec, &r); err != nil {
				t.Fatal(err)
			}
			args = []string{"swap", "--api", url, "--profiles", c.profile, "--record", rec, "--apply"}
			if c.accept {
				args = append(args, "--accept-static-needs", c.profile)
			}
			code, _, errs := tool(t, args...)
			swapped := f.profiles[c.profile+LlamaSuffix] != nil
			if c.says == "" && (code != 0 || !swapped) || c.says != "" && (code != 1 || swapped || !strings.Contains(errs, c.says)) {
				t.Fatalf("exit %d, swapped %v, want %q: %s", code, swapped, c.says, errs)
			}
			// the way back is never held back
			if swapped {
				f.settings["fill_reserve_kib_per_token"] = 8
				f.plans[c.profile+LlamaSuffix], f.plans[c.profile] = f.plans[c.profile], f.plans[c.profile+TwinSuffix]
				if code, _, errs := tool(t, "unswap", "--api", url, "--profiles", c.profile, "--apply"); code != 0 {
					t.Fatalf("unswap: exit %d %s", code, errs)
				}
			}
		})
	}
}
