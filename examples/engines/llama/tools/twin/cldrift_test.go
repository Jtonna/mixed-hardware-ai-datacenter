package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// A twin's CL table is frozen at make time (release review, wave 1
// addendum, item 4): twin plan, and so swap's recheck, fails parity once a
// setting the twin's table holds changed on live, before and after the
// swap; so does compare on a twin captured after the change; and a twin
// made by the tool before the fix (the 7 pre-R5 keys) fails until made
// again.
func TestPlanFailsOnASettingChangedSinceMake(t *testing.T) {
	for _, c := range []struct {
		name  string
		edit  func(f *fakeAPI)
		field string
	}{
		{"the fill reserve turned on", func(f *fakeAPI) { f.settings["fill_reserve_kib_per_token"] = 8 }, "script CL fill_reserve_kib_per_token (changed since make"},
		{"worker_model_dir turned off", func(f *fakeAPI) { f.settings["worker_model_dir"] = false }, "script CL worker_model_dir (changed since make"},
		{"count_host_memory turned on", func(f *fakeAPI) { f.settings["count_host_memory"] = true }, "script CL count_host_memory (changed since make"},
		{"a twin of the old tool (7 keys)", func(f *fakeAPI) {
			b := f.profiles["alpha--script"]
			b["script"] = dropCL(str(b["script"]), "cache_ram_mib", "count_host_memory", "fill_reserve_kib_per_token")
		}, "script CL cache_ram_mib (read by the script"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
				t.Fatal(errs)
			}
			if code, out, _ := tool(t, "plan", "--api", url, "--profiles", "alpha"); code != 0 {
				t.Fatalf("just made: exit %d %s", code, out)
			}
			c.edit(f)
			code, out, _ := tool(t, "plan", "--api", url, "--profiles", "alpha")
			res := decode[PlanOut](t, out)
			if code != 1 || res.Equal || len(res.Profiles[0].Differences) == 0 || !strings.HasPrefix(res.Profiles[0].Differences[0].Field, c.field) {
				t.Fatalf("exit %d %+v", code, res.Profiles[0].Differences)
			}
		})
	}
}

// After the swap the drift check (P--llama's plan against P's) fails too,
// and so does swap's recheck before an import.
func TestSwapAndDriftCheckFailOnASettingChangedSinceMake(t *testing.T) {
	f, url := fleet(t)
	rec := proven(t, f, url, operatorPass...)
	f.settings["fill_reserve_kib_per_token"] = 8
	code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
	if code == 0 || !strings.Contains(errs, "script CL fill_reserve_kib_per_token") {
		t.Fatalf("swap with the reserve changed since make: exit %d: %s", code, errs)
	}
	f.settings["fill_reserve_kib_per_token"] = 0
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"); code != 0 {
		t.Fatal(errs)
	}
	f.plans["alpha--llama"], f.plans["alpha"] = goPlan(), twinPlan("b1")
	if code, out, _ := tool(t, "plan", "--api", url, "--profiles", "alpha"); code != 0 {
		t.Fatalf("swapped: exit %d %s", code, out)
	}
	f.settings["fill_reserve_kib_per_token"] = 8
	code, out, _ := tool(t, "plan", "--api", url, "--profiles", "alpha")
	res := decode[PlanOut](t, out)
	if code != 1 || res.Profiles[0].Go != "alpha--llama" || !strings.HasPrefix(res.Profiles[0].Differences[0].Field, "script CL fill_reserve_kib_per_token") {
		t.Fatalf("drift check: exit %d %+v", code, res.Profiles[0])
	}
}

// compare: the twin captured after a setting changed differs, P's
// capture carries no check (kind llama), and a twin captured as made
// compares as before.
func TestCompareFailsOnATwinCapturedAfterASettingChanged(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	f.profiles["alpha--script"]["engines"] = map[string]any{"llama": "b1"}
	dir := t.TempDir()
	ca, cb, cc := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json"), filepath.Join(dir, "c.json")
	f.insts["alpha"] = f.instance("alpha", goCmd)
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca); code != 0 {
		t.Fatal(errs)
	}
	f.insts["alpha--script"] = f.instance("alpha--script", twinCmd)
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha--script", "--out", cb); code != 0 {
		t.Fatal(errs)
	}
	f.settings["worker_model_dir"] = false
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha--script", "--out", cc); code != 0 {
		t.Fatal(errs)
	}
	// the setting back: now nothing drifts, and only what the captures
	// recorded can tell them apart
	f.settings["worker_model_dir"] = true
	a, _ := readCapture(ca)
	b, _ := readCapture(cb)
	if a.CL != nil || b.CL == nil || len(b.CL.Drift) != 0 {
		t.Fatalf("checks: P %+v, the twin %+v", a.CL, b.CL)
	}
	code, out, _ := tool(t, "compare", "--api", url, "--a", ca, "--b", cb)
	if res := decode[CompareOut](t, out); code != 3 || res.Result != "incomplete" || !res.B.CLChecked || res.A.CLChecked {
		t.Fatalf("as made: exit %d %+v", code, res)
	}
	code, out, _ = tool(t, "compare", "--api", url, "--a", ca, "--b", cc)
	res := decode[CompareOut](t, out)
	if code != 1 || res.Result != "differ" || !strings.Contains(strings.Join(res.Differences, "; "), "alpha--script: CL worker_model_dir: changed since make (settings false, twin true") {
		t.Fatalf("after the change: exit %d %+v", code, res.Differences)
	}
}

// dropCL is a script with the named keys' lines taken out of its CL table.
func dropCL(src string, keys ...string) string {
	var kept []string
	for _, l := range strings.Split(src, "\n") {
		drop := false
		for _, k := range keys {
			drop = drop || strings.HasPrefix(l, "    \""+k+"\": ")
		}
		if !drop {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}
