package main

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/figures"
)

// "twin figures" over the API's routes: the package figures has the run's
// own tests, internal/e2e the run against a real scheduler.

func figuresFleet(t *testing.T) (*fakeAPI, string) {
	f, url := fleet(t)
	f.profiles["alpha--script"] = map[string]any{"kind": "script", "script": madeScript(t, f), "engines": map[string]any{"llama": "b1"},
		"options": map[string]any{"node": "node-1", "model": "example.gguf", "ctx": "65536", "device_mib": "5953", "figures_build": "b1"}}
	f.plans["alpha--script--figures"] = map[string]any{"action": "reject", "script": map[string]any{"error": map[string]any{"kind": "fail",
		"message": `figures: {"schema":"potluck-figures/1","build":"b2","figures_for":"00112233aabbccdd","host_process_mib":900,` +
			`"checkpoint":{"family":"","cell_bytes":0,"unknown":true},"parts":[{"total_mib":6000,"model_mib":5000,"context_mib":600,"compute_mib":200,"self_mib":5800}]}`}}}
	f.cmds["alpha--script--figures"] = ""
	f.loadAs = "queued"
	return f, url
}

func TestFiguresCommand(t *testing.T) {
	f, url := figuresFleet(t)
	code, out, errs := tool(t, "figures", "alpha--script", "--build", "b2", "--apply", "--api", url)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	res := decode[figures.Out](t, out)
	if !res.Applied || res.Made != "b1" || res.Build != "b2" || len(res.Nodes) != 1 {
		t.Errorf("%+v", res)
	}
	if !strings.Contains(errs, "device_mib") || !strings.Contains(errs, "5953 -> 6000") {
		t.Errorf("old and new are not told: %s", errs)
	}
	p := f.profiles["alpha--script"]
	o := obj(p["options"])
	if str(obj(p["engines"])["llama"]) != "b2" || str(o["figures_build"]) != "b2" || str(o["figures_digests"]) != figuresDigests(f.llama["b2"]) || str(o["figures_for"]) != "00112233aabbccdd" {
		t.Errorf("the profile: %v %v", p["engines"], o)
	}
	if f.profiles["alpha--script--figures"] != nil || len(f.queue) != 0 || f.imports != 2 {
		t.Errorf("left: queue %v, %d imports", f.queue, f.imports)
	}
}

func TestFiguresCommandRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(f *fakeAPI)
		args []string
		want string
	}{
		"no profile":      {nil, []string{"none"}, "no profile none"},
		"kind llama":      {nil, []string{"alpha", "--build", "b1"}, "not kind script"},
		"no pin":          {func(f *fakeAPI) { delete(f.profiles["alpha--script"], "engines") }, []string{"alpha--script"}, "give --build"},
		"build not there": {nil, []string{"alpha--script", "--build", "b7"}, "b7 is not in the engine store"},
		"another library": {func(f *fakeAPI) { f.libs["b2"] = "x = 1\n" }, []string{"alpha--script", "--build", "b2"}, "llama.star"},
		"conflict":        {func(f *fakeAPI) { f.bumpBeforeImport = true }, []string{"alpha--script", "--build", "b2"}, "changed"},
	} {
		f, url := figuresFleet(t)
		if c.set != nil {
			c.set(f)
		}
		code, _, errs := tool(t, append(append([]string{"figures"}, c.args...), "--api", url)...)
		if code == 0 || !strings.Contains(errs, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, errs)
		}
		if f.imports != 0 || f.loads != 0 {
			t.Errorf("%s: a refusal wrote", name)
		}
	}
}

// The nodes as the tool reads them: the scheduler's own machine and nodes
// that left are none, and one that takes no load by itself says so.
func TestFiguresNodes(t *testing.T) {
	f, url := fleet(t)
	node := func(over map[string]any) map[string]any {
		n := map[string]any{"state": "active", "capabilities": []any{"generic_launch", "host_launch"},
			"devices": []any{map[string]any{"name": "Vulkan0", "backend": "vulkan", "total_mib": 14000, "shares_system_memory": true}}}
		for k, v := range over {
			n[k] = v
		}
		return n
	}
	f.platforms = map[string]string{"a": "p", "b": "p", "c": "p", "d": "p", "e": "p", "f": "p"}
	f.nodeExtra = map[string]map[string]any{"a": node(nil), "b": node(map[string]any{"paused": true}), "c": node(map[string]any{"local": true}),
		"d": node(map[string]any{"state": "left"}), "e": node(map[string]any{"excluded": true}), "f": node(map[string]any{"capabilities": []any{}})}
	nodes, err := figuresAPI{Loader{C: &Client{Base: url}}}.Nodes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]figures.Node{}
	for _, n := range nodes {
		got[n.ID] = n
	}
	if a := got["a"]; !a.Takes || !a.Hosts || a.HostLast || a.Device != "Vulkan0" || a.DeviceMiB != 14000 || !a.Shared {
		t.Errorf("a: %+v", a)
	}
	if _, ok := got["c"]; ok || len(got) != 4 || got["b"].Takes || got["e"].Takes || got["f"].Takes {
		t.Errorf("%+v", got)
	}
}
