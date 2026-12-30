package cltable

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// goSettings is GET /api/config/settings on a configuration at Potluck's
// defaults with over set, as JSON decodes it (numbers are float64).
func goSettings(t *testing.T, over map[string]any) map[string]any {
	t.Helper()
	c := &config.Config{Defaults: config.DefaultDefaults(), Logs: config.DefaultLogs()}
	out := map[string]any{}
	for _, f := range config.SettingFields(config.ScopeSettings) {
		v := config.SettingValue(c, f.Scope, f.Key)
		if n, ok := wholeNumber(v); ok {
			v = float64(n)
		}
		out[f.Key] = v
	}
	for k, v := range over {
		if _, ok := out[k]; !ok {
			t.Fatalf("no setting %s", k)
		}
		out[k] = v
	}
	return out
}

// live is a cluster's settings that differ from the defaults.
var live = map[string]any{"worker_model_dir": true, "fill_reserve_kib_per_token": 8.0}

// mustExpect is the settings src's table must hold.
func mustExpect(t *testing.T, src string, settings map[string]any) []string {
	t.Helper()
	use, err := scriptKeys(src, lib.Llama)
	if err != nil {
		t.Fatal(err)
	}
	hold, unknown := expected(use, settings)
	if len(unknown) > 0 {
		t.Fatalf("keys that are no settings: %v", unknown)
	}
	return hold
}

func tableOf(t *testing.T, src string) map[string]any {
	t.Helper()
	tb, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	for _, e := range tb {
		m[e.Key] = e.Value
	}
	return m
}

// single.star's table holds every cluster setting it and the library code
// it reaches read, R5's two keys among them; the made table carries the
// settings' values for each.
func TestSingleTableIsEveryReadSetting(t *testing.T) {
	s := goSettings(t, live)
	exp := mustExpect(t, profiles.Single, s)
	t.Logf("single.star reads the settings %v", exp)
	for _, k := range []string{"fill_reserve_kib_per_token", "count_host_memory", "worker_model_dir", "node_host_cache_ram_mib", "ctx_checkpoints"} {
		if !slices.Contains(exp, k) {
			t.Errorf("the key scan does not find %s read: the scan is broken", k)
		}
	}
	out, err := write(profiles.Single, lib.Llama, s)
	if err != nil {
		t.Fatal(err)
	}
	got := tableOf(t, out)
	if len(got) != len(exp) {
		t.Errorf("the made table has %d keys, %d settings are read", len(got), len(exp))
	}
	for _, k := range exp {
		want, _ := settingValue(k, tableOf(t, profiles.Single)[k], s)
		if got[k] != want {
			t.Errorf("made %s = %v, the setting is %v", k, got[k], want)
		}
	}
	if got["fill_reserve_kib_per_token"] != int64(8) || got["worker_model_dir"] != true {
		t.Errorf("the settings' values not carried: %v", got)
	}
	if d, err := Drift(out, lib.Llama, s, nil); err != nil || len(d) != 0 {
		t.Errorf("a table just made drifts: %v %v", d, err)
	}
}

// The test class the R5 differentials lacked: for every cluster setting
// single.star reaches, a library that reads one more setting on that path
// makes write refuse until the script's table has it, and a table without
// any one read setting is refused, naming it.
func TestWriteRefusesAReadSettingTheTableLacks(t *testing.T) {
	s := goSettings(t, live)
	exp := mustExpect(t, profiles.Single, s)
	n := 0
	for _, k := range exp {
		line := fmt.Sprintf("    %q: ", k)
		var kept []string
		for _, l := range strings.Split(profiles.Single, "\n") {
			if !strings.HasPrefix(l, line) {
				kept = append(kept, l)
			}
		}
		src := strings.Join(kept, "\n")
		if src == profiles.Single {
			t.Fatalf("no line for %s in CL", k)
		}
		if _, err := write(src, lib.Llama, s); err == nil || !strings.Contains(err.Error(), "reads the cluster setting "+k+",") {
			t.Errorf("a table without %s: %v", k, err)
		}
		n++
	}
	// a setting the library starts reading on a path single.star reaches
	const at = "def peaks_in_use(cl):\n"
	for _, k := range []string{"placement_tolerance_mib", "host_lazy_resident_mib"} {
		mut := strings.Replace(lib.Llama, at, at+"    _ = _opt(cl, \""+k+"\", 0)\n", 1)
		if mut == lib.Llama {
			t.Fatal("no peaks_in_use in the library")
		}
		if _, err := write(profiles.Single, mut, s); err == nil || !strings.Contains(err.Error(), "reads the cluster setting "+k+",") {
			t.Errorf("the library reads %s and the table lacks it: %v", k, err)
		}
		// and through a comprehension
		mut = strings.Replace(lib.Llama, at, at+"    _ = {k: _opt(cl, k, 0) for k in [\""+k+"\"]}\n", 1)
		if _, err := write(profiles.Single, mut, s); err == nil || !strings.Contains(err.Error(), "reads the cluster setting "+k+",") {
			t.Errorf("the library reads %s in a comprehension and the table lacks it: %v", k, err)
		}
		// and in a helper only a reached function calls
		mut = strings.Replace(lib.Llama, at, at+"    _ = _cl_probe_helper(cl)\n", 1) + "\ndef _cl_probe_helper(cl):\n    return _opt(cl, \"" + k + "\", 0)\n"
		if _, err := write(profiles.Single, mut, s); err == nil || !strings.Contains(err.Error(), "reads the cluster setting "+k+",") {
			t.Errorf("a helper of a reached function reads %s and the table lacks it: %v", k, err)
		}
		// a helper nothing reached calls is not the script's
		mut = lib.Llama + "\ndef _cl_probe_unused(cl):\n    return _opt(cl, \"" + k + "\", 0)\n"
		if _, err := write(profiles.Single, mut, s); err != nil {
			t.Errorf("a function single.star never reaches reads %s: %v", k, err)
		}
		n += 4
	}
	if n < 16 {
		t.Errorf("%d cases", n)
	}
}

func TestWriteRefusals(t *testing.T) {
	s := goSettings(t, live)
	const at = "    \"host_device_first\": False,\n"
	for _, c := range []struct {
		name, src, lib string
		settings       map[string]any
		want           string
	}{
		{"a key nothing reads", strings.Replace(profiles.Single, at, at+"    \"not_a_key\": 1,\n", 1), lib.Llama, s, "CL has not_a_key, which neither"},
		{"a key the settings lack", profiles.Single, lib.Llama, without(s, "count_host_memory"), "setting count_host_memory is not in GET /api/config/settings"},
		{"a number for a bool", profiles.Single, lib.Llama, with(s, "count_host_memory", 1.0), "setting count_host_memory is 1, not true or false"},
		{"a bool for a number", profiles.Single, lib.Llama, with(s, "fill_reserve_kib_per_token", true), "setting fill_reserve_kib_per_token is true, not a whole number"},
		{"a fraction", profiles.Single, lib.Llama, with(s, "fill_reserve_kib_per_token", 8.5), "not a whole number"},
		{"a computed key", profiles.Single, strings.Replace(lib.Llama, "def peaks_in_use(cl):\n", "def peaks_in_use(cl):\n    _ = _opt(cl, \"x\" + \"y\", 0)\n", 1), s, "not a string literal"},
		{"no CL table", strings.Replace(profiles.Single, "\nCL = {", "\nCX = {", 1), lib.Llama, s, "no CL table"},
	} {
		if _, err := write(c.src, c.lib, c.settings); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// split.star loads no learned-need, peak or host-memory code, so its table
// is the 7 settings it reads and write takes it as it is. That the table is
// complete says nothing about peaks: a split twin keeps its copied figures
// where Go, with the fill reserve on, raises its own to an observed peak.
// No check here sees that; swap refuses every split twin while the reserve
// is on (TestSwapRefusesASplitTwinWhileTheFillReserveIsOn).
func TestSplitTableIsWhatSplitReads(t *testing.T) {
	s := goSettings(t, live)
	exp := mustExpect(t, profiles.Split, s)
	t.Logf("split.star reads the settings %v", exp)
	if _, err := write(profiles.Split, lib.Llama, s); err != nil {
		t.Fatalf("split.star: %v", err)
	}
}

func TestDrift(t *testing.T) {
	s := goSettings(t, live)
	made, err := write(profiles.Single, lib.Llama, s)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		src      string
		settings map[string]any
		want     []string
	}{
		{"as made", made, s, nil},
		{"the reserve changed since", made, with(s, "fill_reserve_kib_per_token", 0.0), []string{"fill_reserve_kib_per_token: changed since make"}},
		{"worker_model_dir turned off", made, with(s, "worker_model_dir", false), []string{"worker_model_dir: changed since make"}},
		{"a pre-fix twin (7 keys)", sevenKeys(t, made), s, []string{"cache_ram_mib: read by", "count_host_memory: read by", "device_overhead_mib: read by", "fill_reserve_kib_per_token: read by", "host_overhead_mib: read by"}},
		{"a setting gone", made, without(s, "host_no_mmap"), []string{"host_no_mmap: not in the settings"}},
		{"a type change", made, with(s, "host_no_mmap", 0.0), []string{"host_no_mmap: setting host_no_mmap is 0, not true or false"}},
	} {
		d, err := Drift(c.src, lib.Llama, c.settings, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []string
		for _, x := range d {
			got = append(got, x.Key+": "+x.Why)
		}
		slices.Sort(got)
		ok := len(got) == len(c.want)
		for i := 0; ok && i < len(got); i++ {
			ok = strings.HasPrefix(got[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: drift %q, want %q", c.name, got, c.want)
		}
	}
}

// sevenKeys is made with only the 7 pre-R5 keys in CL, as the twin tool
// wrote it before this fix.
func sevenKeys(t *testing.T, made string) string {
	var kept []string
	for _, l := range strings.Split(made, "\n") {
		if strings.HasPrefix(l, `    "count_host_memory": `) || strings.HasPrefix(l, `    "fill_reserve_kib_per_token": `) || strings.HasPrefix(l, `    "cache_ram_mib": `) ||
			strings.HasPrefix(l, `    "device_overhead_mib": `) || strings.HasPrefix(l, `    "host_overhead_mib": `) {
			continue
		}
		kept = append(kept, l)
	}
	out := strings.Join(kept, "\n")
	if len(tableOf(t, out)) != 7 {
		t.Fatalf("not 7 keys: %v", tableOf(t, out))
	}
	return out
}

// SameBut lets only the named keys' values differ.
func TestSameBut(t *testing.T) {
	a := "load(\"@llama//llama.star\", \"x\")\n\nCL = {\n    \"m\": 1,\n    \"n\": 2,\n}\n\ndef plan(req, fleet):\n    pass\n"
	for _, c := range []struct {
		b    string
		but  []string
		want bool
	}{
		{a, nil, true},
		{strings.Replace(a, "\"n\": 2", "\"n\": 3", 1), []string{"n"}, true},
		{strings.Replace(a, "\"n\": 2", "\"n\": 3", 1), []string{"m"}, false},
		{strings.Replace(a, "    \"n\": 2,\n", "", 1), []string{"n"}, false},
		{strings.Replace(a, "pass", "return", 1), []string{"n"}, false},
	} {
		if got := SameBut(a, c.b, c.but); got != c.want {
			t.Errorf("%q but %v: %v", c.b, c.but, got)
		}
	}
}

func with(s map[string]any, k string, v any) map[string]any {
	out := map[string]any{}
	for a, b := range s {
		out[a] = b
	}
	out[k] = v
	return out
}

func without(s map[string]any, k string) map[string]any {
	out := with(s, k, nil)
	delete(out, k)
	return out
}
