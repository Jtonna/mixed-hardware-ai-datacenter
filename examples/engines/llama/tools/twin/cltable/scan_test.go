package cltable

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
)

// inPeaks is the library with body at the start of peaks_in_use(cl), which
// single.star reaches, and more (functions) at its end.
func inPeaks(t *testing.T, body, more string) string {
	t.Helper()
	const at = "def peaks_in_use(cl):\n"
	out := strings.Replace(lib.Llama, at, at+"    "+body+"\n", 1)
	if out == lib.Llama {
		t.Fatal("no peaks_in_use in the library")
	}
	return out + more
}

// Review S1: any use of cl that is not a read the scan knows is refused,
// so a setting cannot be read past it: one case per shape. Each reads (or
// could read) the setting placement_tolerance_mib, which single.star's
// table does not hold.
func TestAnUnknownUseOfTheTableIsRefused(t *testing.T) {
	s := goSettings(t, live)
	const k = `"placement_tolerance_mib"`
	for _, c := range []struct{ name, body, more string }{
		{"another parameter name", "_ = _probe(cl)", "\ndef _probe(s):\n    return _opt(s, " + k + ", 0)\n"},
		{"a parameter of another place", "_ = _probe(cl, {})", "\ndef _probe(s, cl):\n    return _opt(s, " + k + ", 0)\n"},
		{"a copy under another name", "c = dict(cl)", ""},
		{"a read off a copy", "_ = dict(cl).get(" + k + ", 0)", ""},
		{"another name", "c = cl", ""},
		{"_dict under another name", "c = _dict(cl)", ""},
		{"a keyword argument of _opt", "_ = _opt(d = cl, k = " + k + ", default = 0)", ""},
		{"a keyword argument", "_ = _probe(s = cl)", "\ndef _probe(s):\n    return _opt(s, " + k + ", 0)\n"},
		{"a bound method", "g = cl.get", ""},
		{"items", "_ = [v for n, v in cl.items() if n == " + k + "]", ""},
		{"iteration in a comprehension", "_ = [n for n in cl]", ""},
		{"iteration in a loop", "for n in cl:\n        pass", ""},
		{"a membership test", "_ = " + k + " in cl", ""},
		{"a merge", "_ = {} | cl", ""},
		{"a list of it", "_ = [cl][0].get(" + k + ")", ""},
		{"a star argument", "_ = _opt(*[cl, " + k + ", 0])", ""},
		{"a place after a star argument", "_ = _probe(*[{}], cl)", "\ndef _probe(s, cl):\n    return _opt(s, " + k + ", 0)\n"},
		{"a write", "cl[" + k + "] = 1", ""},
		{"returned", "return cl", ""},
		{"a function the library does not define", "_ = getattr(cl, \"get\")", ""},
		{"a lambda under another name", "_ = (lambda s: s.get(" + k + "))(cl)", ""},
		{"the stored copy under another name", "_ = _probe({})", "\ndef _probe(live):\n    c = _dict(live.get(\"cl\"))\n    return c.get(" + k + ")\n"},
		{"the stored copy by index", "_ = _probe({})", "\ndef _probe(live):\n    c = live[\"cl\"]\n    return c.get(" + k + ")\n"},
	} {
		if _, err := write(profiles.Single, inPeaks(t, c.body, c.more), s); err == nil || !strings.Contains(err.Error(), "uses the CL table in a way the twin tool does not know (llama.star:") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// a read inline off the stored copy is seen as a read
	for _, read := range []string{"_dict(live.get(\"cl\")).get(" + k + ")", "live[\"cl\"].get(" + k + ")", "_opt(_opt(live, \"cl\", {}), " + k + ", 0)"} {
		if _, err := write(profiles.Single, inPeaks(t, "_ = _probe({})", "\ndef _probe(live):\n    return "+read+"\n"), s); err == nil || !strings.Contains(err.Error(), "reads the cluster setting placement_tolerance_mib,") {
			t.Errorf("%s: %v", read, err)
		}
	}
	// a function defined twice: the scan would know one body only
	if _, err := write(profiles.Single, lib.Llama+"\ndef peaks_in_use(cl):\n    return False\n", s); err == nil || !strings.Contains(err.Error(), "defines peaks_in_use twice") {
		t.Errorf("a function defined twice: %v", err)
	}
	// a while loop is walked like any other statement
	if _, err := write(profiles.Single, inPeaks(t, "while _opt(cl, "+k+", 0) > 0:\n        break", ""), s); err == nil || !strings.Contains(err.Error(), "reads the cluster setting placement_tolerance_mib,") {
		t.Errorf("a read in a while loop: %v", err)
	}
}

// S1 for the profile script: the table under another name, and code of a
// second module, which the scan does not read.
func TestAnUnknownUseInTheScriptIsRefused(t *testing.T) {
	s := goSettings(t, live)
	const at = "    cl = cluster_settings(CL)\n"
	if !strings.Contains(profiles.Single, at) {
		t.Fatal("single.star does not call cluster_settings(CL)")
	}
	in := func(line string) string { return strings.Replace(profiles.Single, at, at+"    "+line+"\n", 1) }
	for _, c := range []struct{ name, src, want string }{
		{"the table under another name", in("c = CL"), "uses the CL table in a way"},
		{"the settings under another name", in("c = cluster_settings(CL)"), "uses the CL table in a way"},
		{"the table to a function of another parameter name", in("_ = _opt2(CL)") + "\ndef _opt2(d):\n    return d\n", "uses the CL table in a way"},
		{"a second module", "load(\"@llama//more.star\", \"more\")\n" + profiles.Single, "loads @llama//more.star, which the twin tool does not read"},
	} {
		if _, err := write(c.src, lib.Llama, s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := write(profiles.Single, "load(\"@llama//more.star\", \"more\")\n"+lib.Llama, s); err == nil || !strings.Contains(err.Error(), "loads @llama//more.star, which the twin tool does not read") {
		t.Errorf("a library that loads a second module: %v", err)
	}
	// a load under another name still reaches the library's function
	renamed := strings.Replace(strings.Replace(profiles.Single, `"hosted_roles"`, `hr = "hosted_roles"`, 1), "hosted_roles(e,", "hr(e,", 1)
	if out, err := write(renamed, lib.Llama, s); err != nil || out == "" {
		t.Errorf("a renamed load: %v", err)
	}
}

// M2: engine_settings.llama is laid over the table only by a script that
// runs on cluster_settings(CL), as single.star does. split.star passes CL
// on as it is, so an engine setting neither changes a split twin nor hides
// that its table is not the settings. A script that does both is refused.
func TestTheEngineSettingsCountOnlyWhereTheScriptReadsThem(t *testing.T) {
	s := goSettings(t, live)
	single, err := write(profiles.Single, lib.Llama, s)
	if err != nil {
		t.Fatal(err)
	}
	split, err := write(profiles.Split, lib.Llama, s)
	if err != nil {
		t.Fatal(err)
	}
	engine := map[string]any{"host_no_mmap": true}
	for _, c := range []struct {
		name, src string
		settings  map[string]any
		drifts    bool
	}{
		{"single, the engine's value is not the setting", single, s, true},
		{"split, the engine's value is not the setting", split, s, false},
		{"single, the setting moved to the engine's value", single, with(s, "host_no_mmap", true), false},
		{"split, the setting moved to the engine's value", split, with(s, "host_no_mmap", true), true},
	} {
		d, err := Drift(c.src, lib.Llama, c.settings, engine)
		if err != nil || (len(d) > 0) != c.drifts || (c.drifts && d[0].Key != "host_no_mmap") {
			t.Errorf("%s: drift %+v (%v), want one: %v", c.name, d, err, c.drifts)
		}
	}
	const at = "    cl = cluster_settings(CL)\n"
	both := strings.Replace(profiles.Single, at, at+"    _ = _bare(CL)\n", 1) + "\ndef _bare(CL):\n    return CL.get(\"host_no_mmap\")\n"
	if _, err := write(both, lib.Llama, s); err == nil || !strings.Contains(err.Error(), "both as it is and through cluster_settings") {
		t.Errorf("a script that uses both: %v", err)
	}
}

// S6: a key the library reads off the table that is neither a cluster
// setting now nor a listed computed key is refused by make and reported by
// the drift check, never taken for "not a setting": the scheduler may name
// the setting otherwise, or be older than the library.
func TestAReadKeyTheSettingsDoNotListIsRefused(t *testing.T) {
	s := goSettings(t, live)
	made, err := write(profiles.Single, lib.Llama, s)
	if err != nil {
		t.Fatal(err)
	}
	mut := inPeaks(t, "_ = _opt(cl, \"a_new_setting\", 0)", "")
	const want = "reads a_new_setting off the CL table, which GET /api/config/settings does not list"
	if _, err := write(profiles.Single, mut, s); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("write: %v", err)
	}
	d, err := Drift(made, mut, s, nil)
	if err != nil || len(d) != 1 || d[0].Key != "a_new_setting" || !strings.Contains(d[0].Why, "not in the settings") {
		t.Errorf("Drift: %+v %v", d, err)
	}
	// a table without a key the settings do not list either: still named
	const k = "host_no_mmap"
	if _, err := write(strings.Replace(profiles.Single, "    \""+k+"\": False,\n", "", 1), lib.Llama, without(s, k)); err == nil || !strings.Contains(err.Error(), "reads "+k+" off the CL table, which GET") {
		t.Errorf("a key neither the table nor the settings have: %v", err)
	}
	// a computed key is excused by the list, and by nothing else
	computedKeys["a_new_setting"] = true
	defer delete(computedKeys, "a_new_setting")
	if _, err := write(profiles.Single, mut, s); err != nil {
		t.Errorf("a listed computed key: %v", err)
	}
}

// The list of computed keys holds only keys a profile script's path reads
// and the settings do not have: today none, so every key read is a cluster
// setting.
func TestComputedKeysAreReadAndNotSettings(t *testing.T) {
	s := goSettings(t, nil)
	read := map[string]bool{}
	for name, src := range map[string]string{"single.star": profiles.Single, "split.star": profiles.Split} {
		use, err := scriptKeys(src, lib.Llama)
		if err != nil || len(use.keys) < 7 {
			t.Fatalf("%s: %v %v", name, use.keys, err)
		}
		for _, k := range use.keys {
			read[k] = true
			if _, ok := s[k]; !ok && !computedKeys[k] {
				t.Errorf("%s reads %s, neither a setting nor a computed key", name, k)
			}
		}
	}
	for k := range computedKeys {
		if _, ok := s[k]; ok || !read[k] {
			t.Errorf("computed key %s: a setting (%v) or read by no script (%v)", k, ok, !read[k])
		}
	}
}
