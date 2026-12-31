package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
)

// Every command that worked on built-in profiles refuses with one sentence
// and calls nothing.
func TestRemovedCommandsRefuse(t *testing.T) {
	f, url := fleet(t)
	for _, args := range [][]string{
		{"make", "--profiles", "alpha", "--build", "b1", "--apply"},
		{"make", "--refresh", "--profiles", "alpha", "--build", "b1"},
		{"plan", "--profiles", "alpha"},
		{"swap", "--profiles", "alpha", "--record", "r"},
		{"unswap", "--profiles", "alpha", "--apply"},
		{"record", "--file", "r", "--profile", "alpha"},
		{"compare", "--a", "a", "--b", "b"},
	} {
		code, out, errs := tool(t, append(args, "--api", url)...)
		if code != 1 || out != "" || strings.Count(errs, "\n") != 1 || !strings.Contains(errs, "which this version of Potluck does not run") {
			t.Errorf("%v: exit %d: %s%s", args, code, out, errs)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls: %v", f.calls)
	}
}

func newProfile(t *testing.T, url, name string, args ...string) (int, NewProfileOut, string) {
	t.Helper()
	code, out, errs := tool(t, append([]string{"profile", "new", name, "--api", url, "--build", "b1", "--model", "example.gguf", "--ctx", "8192"}, args...)...)
	var v NewProfileOut
	if out != "" {
		v = decode[NewProfileOut](t, out)
	}
	return code, v, errs
}

func TestProfileNewOneNode(t *testing.T) {
	f, url := fleet(t)
	args := []string{"--host", "node-1", "--parallel", "2", "--kv-quant", "q8_0", "--flash-attn", "--arg=-t", "--arg=6", "--ram-mib", "512"}

	// a dry run writes nothing
	code, v, errs := newProfile(t, url, "fresh:8k", args...)
	if code != 0 || v.Applied || f.profiles["fresh:8k"] != nil || f.revision != 100 || !strings.Contains(errs, "dry run") {
		t.Fatalf("dry run: exit %d %+v: %s", code, v, errs)
	}
	code, v, errs = newProfile(t, url, "fresh:8k", append(args, "--apply")...)
	p := f.profiles["fresh:8k"]
	if code != 0 || !v.Applied || v.NewRevision != 101 || p == nil || f.imports != 0 {
		t.Fatalf("exit %d %+v: %s", code, v, errs)
	}
	if kindOf(p) != "script" || p["stage"] != "test" || str(obj(p["engines"])["llama"]) != "b1" || str(p["script"]) != madeScript(t, f) {
		t.Errorf("the profile: kind %v, stage %v, engines %v", p["kind"], p["stage"], p["engines"])
	}
	want := `{"ctx":8192,"extra_arg_1":"-t","extra_arg_2":"6","flash_attn":true,"kv_quant":"q8_0","model":"example.gguf","node":"node-1","parallel":2,"ram_mib":512}`
	if got, _ := json.Marshal(p["options"]); string(got) != want {
		t.Errorf("options %s\nwant    %s", got, want)
	}
	// its script refuses a load until the figures are there
	if _, err := runTwin(t, p, f, "b1"); err == nil || !strings.Contains(err.Error(), "device_mib") {
		t.Errorf("without figures: %v", err)
	}
	if code, _, errs := newProfile(t, url, "fresh:8k", args...); code != 1 || !strings.Contains(errs, "is there already") {
		t.Errorf("again: exit %d: %s", code, errs)
	}
}

func TestProfileNewGroup(t *testing.T) {
	f, url := fleet(t)
	group := []string{"--group-platform", "linux-x86_64-vulkan", "--apply"}
	code, _, errs := newProfile(t, url, "g1", append(group, "--host", "node-1", "--workers", "2", "--shares", "4,2,1", "--ram-mib", "900,0,0", "--shared-memory", "true")...)
	if code != 0 {
		t.Fatal(errs)
	}
	want := `{"ctx":8192,"group_platform":"linux-x86_64-vulkan","group_shared_memory":true,"host":"node-1","model":"example.gguf","n_layer":0,` +
		`"ram_mib_1":900,"ram_mib_2":0,"ram_mib_3":0,"weight_1":4,"weight_2":2,"weight_3":1,"workers":2}`
	if got, _ := json.Marshal(f.profiles["g1"]["options"]); string(got) != want {
		t.Errorf("options %s\nwant    %s", got, want)
	}
	if !strings.Contains(str(f.profiles["g1"]["script"]), "def group_hosts(") {
		t.Error("g1 does not run group-split.star")
	}
	code, _, errs = newProfile(t, url, "g2", append(group, "--host-from-group", "--workers", "1", "--shares", "1,3", "--n-layer", "32")...)
	if code != 0 {
		t.Fatal(errs)
	}
	want = `{"ctx":8192,"group_platform":"linux-x86_64-vulkan","host_from_group":true,"model":"example.gguf","n_layer":32,"weight_1":1,"weight_2":3,"workers":1}`
	if got, _ := json.Marshal(f.profiles["g2"]["options"]); string(got) != want {
		t.Errorf("options %s\nwant    %s", got, want)
	}
}

// The script of a new profile gets engine_settings.llama in its table, also
// from a scheduler whose cluster settings no longer have the llama values.
func TestProfileNewTakesTheEngineSettings(t *testing.T) {
	f, url := fleet(t)
	f.settings = map[string]any{"max_pool": 4, "worker_model_dir": true}
	f.engineSettings = map[string]map[string]any{"llama": {"ctx_checkpoints": 7}}
	if code, _, errs := newProfile(t, url, "fresh", "--host", "node-1", "--apply"); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	for _, want := range []string{`"ctx_checkpoints": 7,`, `"worker_model_dir": True,`, `"device_overhead_mib": 128,`} {
		if !strings.Contains(str(f.profiles["fresh"]["script"]), want) {
			t.Errorf("no %s in the profile's table", want)
		}
	}
	f.engineSettings["llama"]["ctx_checkpoints"] = "7"
	if code, _, errs := newProfile(t, url, "wrong", "--host", "node-1", "--apply"); code != 1 || !strings.Contains(errs, "ctx_checkpoints is 7, not a whole number") {
		t.Errorf("a value of another type: exit %d: %s", code, errs)
	}
}

func TestProfileNewRefusals(t *testing.T) {
	one := []string{"--host", "node-1"}
	group := func(more ...string) []string {
		return append([]string{"--group-platform", "linux-x86_64-vulkan", "--host-from-group"}, more...)
	}
	for name, c := range map[string]struct {
		args []string
		set  func(f *fakeAPI)
		code int
		want string
	}{
		"no host":           {nil, nil, 2, "--host or --host-from-group"},
		"both hosts":        {append(group(), "--host", "node-1"), nil, 2, "one of the two"},
		"group flags alone": {append([]string{"--workers", "1"}, one...), nil, 2, "give --group-platform"},
		"no shares":         {group("--workers", "1"), nil, 2, "want 2"},
		"shares are 0":      {group("--workers", "1", "--shares", "0,0"), nil, 2, "add up to 0"},
		"no worker count":   {group("--shares", "1"), nil, 2, "--workers"},
		"layer count":       {group("--workers", "1", "--shares", "1,1"), nil, 2, "--n-layer"},
		"not a number":      {group("--workers", "1", "--shares", "1,x"), nil, 2, "whole numbers"},
		"build not there":   {append([]string{"--build", "b7"}, one...), nil, 1, "b7 is not in the engine store"},
		"another library":   {one, func(f *fakeAPI) { f.libs["b1"] = "x = 1\n" }, 1, "llama.star"},
		"no model file":     {append([]string{"--model", "none.gguf"}, one...), nil, 1, "knows no model file"},
		"no node":           {[]string{"--host", "node-9"}, nil, 1, "no node node-9"},
		"node's platform":   {one, func(f *fakeAPI) { f.platforms["node-1"] = "p" }, 1, "no programs for node node-1"},
		"group's platform":  {[]string{"--group-platform", "p", "--host-from-group", "--workers", "0", "--shares", "1"}, nil, 1, "no programs for platform p"},
		"conflict":          {one, func(f *fakeAPI) { f.bumpBeforeImport = true }, 1, "changed since revision"},
	} {
		f, url := fleet(t)
		if c.set != nil {
			c.set(f)
		}
		n := len(f.profiles)
		code, _, errs := newProfile(t, url, "fresh", append(c.args, "--apply")...)
		if code != c.code || !strings.Contains(errs, c.want) || len(f.profiles) != n {
			t.Errorf("%s: exit %d: %s", name, code, errs)
		}
	}
	if code, _, errs := tool(t, "profile", "new"); code != 2 || !strings.Contains(errs, "want: twin profile new") {
		t.Errorf("no name: exit %d: %s", code, errs)
	}
}

// The template has the shape profile new writes: the same fields, and every
// option it names is one the script of that shape knows.
func TestTemplateIsWhatProfileNewFills(t *testing.T) {
	var tpl map[string]map[string]any
	if err := json.Unmarshal([]byte(profiles.Template), &tpl); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"one_node": profiles.Single, "group": profiles.GroupSplit} {
		p := tpl[name]
		if len(p) != 6 || p["kind"] != "script" || p["stage"] != "test" || obj(p["engines"])["llama"] == nil {
			t.Fatalf("%s: %v", name, p)
		}
		for k := range obj(p["options"]) {
			if !strings.Contains(src, `"`+strings.TrimRight(k, "0123456789")+`"`) {
				t.Errorf("%s: its script has no option %s", name, k)
			}
		}
	}
}

// newlyMeasured is a script profile without an original, with its figures.
func newlyMeasured(t *testing.T) (*fakeAPI, string) {
	f, url := fleet(t)
	f.profiles["fresh"] = map[string]any{"kind": "script", "stage": "test", "script": madeScript(t, f), "engines": map[string]any{"llama": "b1"},
		"options": map[string]any{"node": "node-1", "model": "example.gguf", "ctx": 8192, "device_mib": 5953, "figures_build": "b1", "figures_digests": figuresDigests(f.llama["b1"])}}
	f.plans["fresh"], f.cmds["fresh"] = twinPlan("b1"), serverCmd
	f.answers["fresh"] = func(int) string { return goodAnswer }
	return f, url
}

// twin test loads the profile it is given, which needs no original.
func TestModelTestOfAProfileWithoutAnOriginal(t *testing.T) {
	f, url := newlyMeasured(t)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	code, v, errs := runModelTest(t, url, file, "fresh")
	if code != 0 || v["pass"] != true || str(v["twin"]) != "fresh" || str(obj(v["model"])["file"]) != "example.gguf" || f.loads != 1 || len(f.insts) != 0 || lineCount(t, file) != 1 {
		t.Fatalf("exit %d, loads %d, loaded %v: %s\n%v", code, f.loads, f.insts, errs, v)
	}
}

func TestModelTestRefusesBeforeTheLoad(t *testing.T) {
	for name, c := range map[string]struct {
		p    string
		set  func(f *fakeAPI)
		want string
	}{
		"no profile":  {"none", nil, "no profile none"},
		"built-in":    {"old", func(f *fakeAPI) { f.profiles["old"] = map[string]any{"model": "example.gguf"} }, "old is kind llama"},
		"no pin":      {"fresh", func(f *fakeAPI) { delete(f.profiles["fresh"], "engines") }, "pins no llama build"},
		"no figures":  {"fresh", func(f *fakeAPI) { delete(obj(f.profiles["fresh"]["options"]), "figures_build") }, "run twin figures fresh --apply"},
		"old figures": {"fresh", func(f *fakeAPI) { obj(f.profiles["fresh"]["engines"])["llama"] = "b2" }, "run twin figures fresh --apply"},
		"library":     {"fresh", func(f *fakeAPI) { f.libs["b1"] = "x = 1\n" }, "llama.star"},
	} {
		t.Run(name, func(t *testing.T) {
			f, url := newlyMeasured(t)
			if c.set != nil {
				c.set(f)
			}
			code, _, errs := runModelTest(t, url, filepath.Join(t.TempDir(), "x"), c.p)
			if code != 1 || !strings.Contains(errs, c.want) || f.loads != 0 {
				t.Errorf("exit %d, loads %d: %s", code, f.loads, errs)
			}
		})
	}
}
