package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/pool"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
)

// Group twins (group.go) on a fleet of a machine with its own GPU (gpu-1)
// and five alike shared-memory nodes (zone-1 ... zone-5). The twin's plan
// is what its own script gives (fakeAPI.render), whole.

const (
	cudaPlatform   = "linux-x86_64-cuda"
	vulkanPlatform = "linux-x86_64-vulkan"
)

// zoneFleet is fleet with the group's nodes and no profile but alpha.
func zoneFleet(t *testing.T) (*fakeAPI, string) {
	f, url := fleet(t)
	f.render = true
	f.platforms, f.nodeExtra, f.scriptNodes = map[string]string{}, map[string]map[string]any{}, nil
	add := func(id, platform, device string, shared bool) {
		caps := []string{"generic_launch", agentproto.CapHostLaunch, agentproto.CapHostDeviceLast}
		f.platforms[id] = platform
		f.nodeExtra[id] = map[string]any{"capabilities": caps, "devices": []any{map[string]any{"name": device, "shares_system_memory": shared}}}
		n := script.NodeFacts{ID: id, Name: id, Platform: platform, Tier: "t", FreeDeviceMiB: 14000, FreeRAMMiB: 14000, TotalDeviceMiB: 14336,
			FreeDeviceMiBIfEvicted: 14000, FreeRAMMiBIfEvicted: 14000,
			SharedMemory: shared, LinkMBs: 100, Capabilities: caps, Devices: []script.Device{{Name: device}}}
		f.scriptNodes = append(f.scriptNodes, n)
	}
	add("gpu-1", cudaPlatform, "CUDA0", false)
	add("gpu-3", cudaPlatform, "CUDA0", false)
	for i := 1; i <= 5; i++ {
		add(fmt.Sprintf("zone-%d", i), vulkanPlatform, "Vulkan0", true)
	}
	return f, url
}

// auto adds profile name as Go plans it now: on nodes (the host first),
// with needs 7000, 6900, ... MiB. Over two or more nodes it is a forced
// split with weights, the host SECOND in force_nodes, as the group-hosted
// ones are. The plan is shaped as the scheduler's own answer for a kind:
// llama profile (TestGoPlanShape in internal/scheduler): no role and no
// share, the placement in the placer's order, the memory rows host first,
// and the projection run it names in GET /api/needs, whose devices are the
// host's last.
func (f *fakeAPI) auto(name string, weights []int, nodes ...string) map[string]any {
	p := map[string]any{"model": name + ".gguf", "ctx": 32768, "kv_quant": "q8_0", "flash_attn": true, "load_timeout": "8m",
		"stage": "production", "extra_args": []any{"-t", "6"}}
	f.models[name+".gguf"] = [2]int64{4096, 1700000000000}
	var ids, pl, rows, ts []any
	for i, n := range nodes {
		shared := obj(list(f.nodeExtra[n]["devices"])[0])["shares_system_memory"]
		ids, ts = append(ids, n), append(ts, weights[i])
		rows = append(rows, map[string]any{"id": n, "will_take_mib": 7000 - 100*i, "shared": shared,
			"projected_model_mib": 5000 - 100*i, "projected_context_mib": 400 + i, "projected_compute_mib": 300 + i})
	}
	if len(nodes) > 1 {
		ids[0], ids[1], ts[0], ts[1] = ids[1], ids[0], ts[1], ts[0]
		p["force_nodes"], p["tensor_split"] = ids, ts
	}
	for _, n := range ids {
		pl = append(pl, map[string]any{"id": n, "addr": "", "local": false, "memory": []any{}, "budget_mib": 11800})
	}
	f.profiles[name] = p
	f.plans[name] = map[string]any{"action": "start", "ctx": 32768, "host": "node", "host_node": nodes[0], "victims": []any{},
		"placement": pl, "memory": map[string]any{"nodes": rows, "projection": map[string]any{"state": "used", "llama_build": "b1"}}}
	m := obj(f.plans[name]["memory"])
	at := fmt.Sprintf("2026-12-28T07:00:%02d.123Z", len(f.runs))
	obj(m["projection"])["measured_at"] = at
	var devices []any
	var split []string
	for i := range nodes {
		i = (i + 1) % len(nodes)
		row := obj(list(m["nodes"])[i])
		split = append(split, fmt.Sprint(weights[i]))
		devices = append(devices, map[string]any{"name": fmt.Sprintf("RPC%d", len(devices)), "node": "another node of its kind",
			"model_mib": row["projected_model_mib"], "context_mib": row["projected_context_mib"], "compute_mib": row["projected_compute_mib"]})
	}
	f.runs = append(f.runs, map[string]any{"measured_at": "2026-12-01T00:00:00Z", "argv": []any{"--tensor-split", "1,1"}, "devices": []any{}},
		map[string]any{"measured_at": at, "devices": devices, "host_model_mib": 11260, "host_lazy_mib": 10987, "host_compute_mib": 55, "host_output_mib": 1, "argv": []any{"--model", p["model"], "--ctx-size", "32768", "--tensor-split", strings.Join(split, ",")}})
	if run := obj(f.runs[len(f.runs)-1]); len(nodes) == 1 { // one device: no split on its command line
		run["argv"] = list(run["argv"])[:4]
	}
	f.plans[name+"--script"] = map[string]any{} // whole from its script
	f.plans[name+"--llama"] = f.plans[name]
	f.cmds[name+"--script"] = twinCmd
	f.answers[name+"--script"] = func(int) string { return goodAnswer }
	return p
}

// automatic is auto with an automatic placement: the plan's placement does
// not hold the host, and the split is only in the projection run the plan
// names.
func (f *fakeAPI) automatic(name string, weights []int, nodes ...string) map[string]any {
	p := f.auto(name, weights, nodes...)
	delete(p, "force_nodes")
	delete(p, "tensor_split")
	plan := f.plans[name]
	plan["placement"] = slices.DeleteFunc(list(plan["placement"]), func(n any) bool { return obj(n)["id"] == nodes[0] })
	return p
}

// An automatic placement's weights are the split of the projection run its
// plan names, the host's first; make, plan and the launch read them alike.
func TestMakeAutomaticGroupTwin(t *testing.T) {
	f, url := zoneFleet(t)
	f.automatic("beta", []int{8, 18, 16}, "gpu-1", "zone-1", "zone-2")
	tw := makeGroup(t, url, "beta", "--n-layer", "beta=41")
	opts := canon(obj(f.profiles["beta--script"]["options"])).(map[string]any)
	for k, want := range map[string]any{"host": "gpu-1", "workers": 2.0, "weight_1": 8.0, "weight_2": 18.0, "weight_3": 16.0} {
		if fmt.Sprint(opts[k]) != fmt.Sprint(want) {
			t.Errorf("%s is %v, want %v (%v)", k, opts[k], want, tw)
		}
	}
	code, out, errs := tool(t, "plan", "--api", url, "--profiles", "beta")
	if res := decode[PlanOut](t, out); code != 0 || !res.Equal {
		t.Fatalf("plan: exit %d %s %+v", code, errs, res)
	}
	// Go splits otherwise now: the shares are not compared, and plan says so
	obj(f.runs[1])["argv"].([]any)[5] = "17,17,8"
	code, out, errs = tool(t, "plan", "--api", url, "--profiles", "beta")
	if res := decode[PlanOut](t, out); code != 0 || !res.Equal || res.Profiles[0].NotCompared != shareNote || !strings.Contains(errs, "beta: split shares not compared: plan parity not required (owner's rule)") {
		t.Fatalf("plan with another split: exit %d %s %s", code, out, errs)
	}
	// on nodes of the group only, whose host has no RAM figure to read
	f.automatic("gamma", []int{9, 14, 9}, "zone-1", "zone-2", "zone-3")
	makeGroup(t, url, "gamma", "--n-layer", "gamma=31")
	if o := obj(f.profiles["gamma--script"]["options"]); o["host_from_group"] != true || fmt.Sprint([]any{o["weight_1"], o["weight_2"], o["weight_3"]}) != "[9 14 9]" {
		t.Errorf("a group only: %v", o)
	}
	if pc := planned(t, url, "gamma"); !pc.Equal {
		t.Errorf("plan of a group only: %+v", pc.Differences)
	}
}

// Five nodes of the group and a named host beside them are one twin: the
// host is not of the group and is not counted.
func TestMakeFiveGroupNodesAndAHost(t *testing.T) {
	f, url := zoneFleet(t)
	p := f.auto("beta", []int{4, 9, 9, 9, 9, 9}, "gpu-1", "zone-1", "zone-2", "zone-3", "zone-4", "zone-5")
	p["host"], p["force_nodes"], p["tensor_split"] = "node", []any{"gpu-1", "zone-1", "zone-2", "zone-3", "zone-4", "zone-5"}, []any{4, 9, 9, 9, 9, 9}
	makeGroup(t, url, "beta", "--n-layer", "beta=48")
	o := obj(f.profiles["beta--script"]["options"])
	if o["host"] != "gpu-1" || fmt.Sprint(o["workers"]) != "5" || fmt.Sprint(o["weight_1"]) != "4" || fmt.Sprint(o["weight_6"]) != "9" {
		t.Errorf("options %v", o)
	}
	if pc := planned(t, url, "beta"); !pc.Equal {
		t.Errorf("plan: %+v", pc.Differences)
	}
}

// Every way the projection run is not the plan's is refused.
func TestAutomaticSplitRefusals(t *testing.T) {
	run := func(f *fakeAPI) map[string]any { return obj(f.runs[1]) }
	dev := func(f *fakeAPI, i int) map[string]any { return obj(list(run(f)["devices"])[i]) }
	proj := func(f *fakeAPI) map[string]any { return obj(obj(f.plans["beta"]["memory"])["projection"]) }
	logged := func(f *fakeAPI) []any { // the run's devices, as a load logged them
		var out []any
		for i := range list(run(f)["devices"]) {
			out = append(out, maps.Clone(dev(f, i)))
			dev(f, i)["model_mib"] = 1
		}
		return out
	}
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI)
		says string // "": made
	}{
		{"as planned", func(f *fakeAPI) {}, ""},
		{"figures corrected by a load", func(f *fakeAPI) { run(f)["self_check"] = map[string]any{"devices": logged(f)} }, ""},
		{"the run is not there", func(f *fakeAPI) { f.runs = f.runs[:1] }, "has no projection run of 2026-12-28T07:00:00.123Z"},
		{"the plan names no run", func(f *fakeAPI) { delete(proj(f), "measured_at") }, "names no projection run"},
		{"the projection is not used", func(f *fakeAPI) { proj(f)["state"] = "untrusted" }, `names no projection run (state "untrusted")`},
		{"another model", func(f *fakeAPI) { list(run(f)["argv"])[1] = "other.gguf" }, "is of other.gguf at ctx 32768"},
		{"another context", func(f *fakeAPI) { list(run(f)["argv"])[3] = "65536" }, "at ctx 65536, not of the plan's"},
		{"a weight too few", func(f *fakeAPI) { list(run(f)["argv"])[5] = "18,16" }, "has 2 weights and 3 devices for the plan's 3 nodes"},
		{"a device too few", func(f *fakeAPI) { run(f)["devices"] = list(run(f)["devices"])[:2] }, "has 3 weights and 2 devices"},
		{"the host's device first", func(f *fakeAPI) {
			d := list(run(f)["devices"])
			run(f)["devices"], list(run(f)["argv"])[5] = []any{d[2], d[0], d[1]}, "8,18,16"
		}, ""},
		{"the workers' devices the other way", func(f *fakeAPI) {
			d := list(run(f)["devices"])
			run(f)["devices"] = []any{d[1], d[0], d[2]}
		}, "has other figures"},
		{"alike devices, other weights", func(f *fakeAPI) {
			for i := range 3 {
				maps.Copy(obj(list(obj(f.plans["beta"]["memory"])["nodes"])[i]), map[string]any{"projected_model_mib": 1, "projected_context_mib": 1, "projected_compute_mib": 1})
				maps.Copy(dev(f, i), map[string]any{"model_mib": 1, "context_mib": 1, "compute_mib": 1})
			}
		}, "which weight is whose is not known"},
		{"no figures", func(f *fakeAPI) {
			for i := range 3 {
				delete(obj(list(obj(f.plans["beta"]["memory"])["nodes"])[i]), "projected_model_mib")
				delete(dev(f, i), "model_mib")
			}
		}, "has other figures"},
		{"another model figure", func(f *fakeAPI) { dev(f, 0)["model_mib"] = 1 }, "has other figures"},
		{"another context figure", func(f *fakeAPI) { dev(f, 0)["context_mib"] = 1 }, "has other figures"},
		{"another compute figure", func(f *fakeAPI) { dev(f, 0)["compute_mib"] = 1 }, "has other figures"},
		{"a split of fractions", func(f *fakeAPI) { list(run(f)["argv"])[5] = "0.4,0.4,0.2" }, "not whole numbers of 0 or more"},
		{"a negative weight", func(f *fakeAPI) { list(run(f)["argv"])[5] = "18,-1,8" }, "not whole numbers of 0 or more"},
		{"a split of nothing", func(f *fakeAPI) { list(run(f)["argv"])[5] = "0,0,0" }, "adds up to 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := zoneFleet(t)
			f.automatic("beta", []int{8, 18, 16}, "gpu-1", "zone-1", "zone-2")
			c.edit(f)
			code, out, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1", "--n-layer", "beta=41", "--apply")
			if o := obj(f.profiles["beta--script"]["options"]); c.says == "" && fmt.Sprint(canon(o["weight_1"]), canon(o["weight_2"]), canon(o["weight_3"])) != "8 18 16" {
				t.Errorf("weights %v %v %v", o["weight_1"], o["weight_2"], o["weight_3"])
			}
			if (code == 0) != (c.says == "") || !strings.Contains(out+errs, c.says) {
				t.Fatalf("exit %d, want %q:\n%s\n%s", code, c.says, out, errs)
			}
		})
	}
}

func (f *fakeAPI) busy(ids ...string) {
	for i := range f.scriptNodes {
		if slices.Contains(ids, f.scriptNodes[i].ID) {
			f.scriptNodes[i].HeldBy, f.scriptNodes[i].FreeDeviceMiB, f.scriptNodes[i].FreeRAMMiB = "other", 100, 100
		}
	}
}

func makeGroup(t *testing.T, url, names string, more ...string) MakeOut {
	t.Helper()
	code, out, errs := tool(t, append([]string{"make", "--api", url, "--profiles", names, "--build", "b1", "--apply"}, more...)...)
	if code != 0 {
		t.Fatalf("make: exit %d: %s\n%s", code, errs, out)
	}
	return decode[MakeOut](t, out)
}

func planned(t *testing.T, url, name string) PlanCompare {
	t.Helper()
	po, err := comparedPlans(t.Context(), &Client{Base: url}, []string{name}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	return po.Profiles[0]
}

// A forced split over alike nodes: every part, the host's too, may
// run on any of them, with the Go plan's shares and needs per part.
func TestMakeGroupTwin(t *testing.T) {
	f, url := zoneFleet(t)
	f.auto("beta", []int{14, 9, 9}, "zone-1", "zone-2", "zone-3")
	makeGroup(t, url, "beta", "--n-layer", "beta=40")
	tw := f.profiles["beta--script"]
	want := map[string]any{"model": "beta.gguf", "ctx": 32768, "kv_quant": "q8_0", "flash_attn": true, "n_layer": 40, "ready_timeout_s": 480,
		"group_platform": vulkanPlatform, "group_shared_memory": true, "host_from_group": true, "workers": 2,
		"weight_1": 14, "weight_2": 9, "weight_3": 9, "device_mib_1": 7000, "device_mib_2": 6900, "device_mib_3": 6800,
		"extra_arg_1": "-t", "extra_arg_2": "6", "figures_build": "b1", "figures_digests": "linux-x86_64-cuda=files:d1c,linux-x86_64-vulkan=files:d1v"}
	if got := tw["options"]; fmt.Sprint(canon(got)) != fmt.Sprint(canon(want)) {
		t.Errorf("options\n got %v\nwant %v", canon(got), canon(want))
	}
	if !isGroupSplit(str(tw["script"])) || !strings.Contains(str(tw["script"]), `"worker_model_dir": True,`) || !strings.Contains(str(tw["description"]), "(group-split.star, ") {
		t.Errorf("not group-split.star with the live CL table: %v", tw["description"])
	}
	for _, n := range []string{"zone-1", "gpu-1"} {
		if strings.Contains(fmt.Sprint(tw["options"]), n) {
			t.Errorf("the twin names %s", n)
		}
	}
	b, _ := json.Marshal(map[string]any{"profiles": f.profiles})
	doc, err := config.ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }}); err != nil {
		t.Fatalf("the configuration does not build: %v", err)
	}
	// the same nodes as Go, then others: equal, the launch too
	if pc := planned(t, url, "beta"); !pc.Equal || len(pc.Notes) != 0 {
		t.Fatalf("%+v", pc)
	}
	f.busy("zone-1", "zone-3")
	pc := planned(t, url, "beta")
	if !pc.Equal {
		t.Fatalf("other free nodes: %+v", pc.Differences)
	}
	// the launch is compared: Go would name another device
	f.nodeExtra["zone-1"]["devices"] = []any{map[string]any{"name": "Vulkan9", "shares_system_memory": true}}
	if pc := planned(t, url, "beta"); pc.Equal || !strings.Contains(fmt.Sprint(pc.Differences), "launch of part 1: argv[") {
		t.Fatalf("another device: %+v", pc.Differences)
	}
	// a refresh keeps it as it is
	if code, out, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "beta", "--build", "b1", "--apply"); code != 0 || !strings.Contains(out, "unchanged") {
		t.Fatalf("refresh: %d %s\n%s", code, errs, out)
	}
}

// What a twin gets by where Go puts the profile.
func TestMakeGroupTwinByPlacement(t *testing.T) {
	for _, c := range []struct {
		name    string
		weights []int
		nodes   []string
		edit    func(p map[string]any)
		want    map[string]any // options; nil: must not be there
		script  string
	}{
		{"one shared-memory node", []int{1}, []string{"zone-2"}, nil,
			map[string]any{"workers": 0, "host_from_group": true, "host": nil, "node": nil, "weight_1": 1, "n_layer": 0}, "group-split.star"},
		{"one node with its own GPU", []int{1}, []string{"gpu-1"}, func(p map[string]any) { p["max_nodes"] = 1 },
			map[string]any{"node": "gpu-1", "device_mib": 7000, "ram_mib": 273 + 1280 + 55 + 1 + 1024 + 4096, "host_from_group": nil, "workers": nil}, "single.star"},
		{"a host with its own GPU", []int{20, 6, 6}, []string{"gpu-1", "zone-1", "zone-2"}, nil,
			map[string]any{"host": "gpu-1", "host_from_group": nil, "workers": 2, "ram_mib_1": 6729, "ram_mib_2": 0, "ram_mib_3": 0, "group_platform": vulkanPlatform, "weight_1": 20, "weight_2": 6, "n_layer": 0}, "group-split.star"},
		{"workers with their own GPU", []int{3, 1}, []string{"gpu-1", "gpu-3"}, nil,
			map[string]any{"host": "gpu-1", "host_from_group": nil, "workers": 1, "group_platform": cudaPlatform, "group_shared_memory": false}, "group-split.star"},
		{"uneven weights, the host's moved to the front with its node", []int{34, 33, 32}, []string{"zone-1", "zone-2", "zone-3"}, nil,
			map[string]any{"host_from_group": true, "weight_1": 34, "weight_2": 33, "weight_3": 32, "node_1": nil}, "group-split.star"},
		{"the host already first", []int{1, 2}, []string{"zone-1", "zone-2"}, func(p map[string]any) {
			p["force_nodes"], p["tensor_split"], p["host"] = []any{"zone-1", "zone-2"}, []any{1, 2}, "node"
		}, map[string]any{"workers": 1, "weight_1": 1, "weight_2": 2}, "group-split.star"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := zoneFleet(t)
			p := f.auto("beta", c.weights, c.nodes...)
			if c.edit != nil {
				c.edit(p)
			}
			more := []string{"--n-layer", "beta=40"}
			if c.want["n_layer"] == 0 {
				more = nil
			}
			makeGroup(t, url, "beta", more...)
			tw := f.profiles["beta--script"]
			opts := obj(canon(tw["options"]))
			for k, v := range c.want {
				if got, ok := opts[k]; ok != (v != nil) || (ok && fmt.Sprint(got) != fmt.Sprint(canon(v))) {
					t.Errorf("option %s = %v, want %v", k, got, v)
				}
			}
			if !strings.Contains(str(tw["description"]), "("+c.script+",") {
				t.Errorf("description %q, want %s", tw["description"], c.script)
			}
			if pc := planned(t, url, "beta"); !pc.Equal {
				t.Errorf("plan: %+v", pc.Differences)
			}
		})
	}
}

func TestMakeGroupRefusals(t *testing.T) {
	three := []string{"zone-1", "zone-2", "zone-3"}
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI, p, plan map[string]any)
		args  []string
		says  string
	}{
		{"six nodes", func(f *fakeAPI, p, plan map[string]any) {
			p["force_nodes"], p["tensor_split"] = []any{"zone-1", "zone-2", "zone-3", "zone-4", "zone-5", "zone-6"}, []any{1, 1, 1, 1, 1, 1}
		}, nil, "it takes 6 nodes of a group: a profile that needs more than 5 stays kind: llama"},
		{"six nodes in the plan", func(f *fakeAPI, p, plan map[string]any) {
			m := obj(plan["memory"])
			m["nodes"] = append(list(m["nodes"]), map[string]any{"id": "a"}, map[string]any{"id": "b"}, map[string]any{"id": "c"})
		}, nil, "it takes 6 nodes of a group"},
		{"host server", func(f *fakeAPI, p, plan map[string]any) { p["host"] = "server" }, nil, "host server: llama-server runs on the scheduler's machine, where no twin puts it: name a node"},
		{"hosted by the scheduler's machine", func(f *fakeAPI, p, plan map[string]any) { delete(plan, "host_node") }, nil, "the Go plan hosts on the scheduler's machine, where no twin puts llama-server: name a node"},
		{"queues", func(f *fakeAPI, p, plan map[string]any) {
			plan["action"], plan["placement"], plan["host_node"] = "queue", []any{}, ""
		}, nil, `says "queue", not start`},
		{"evicts", func(f *fakeAPI, p, plan map[string]any) {
			plan["victims"] = []any{map[string]any{"profile": "other"}}
		}, nil, "evicts 1 instance"},
		{"places nothing", func(f *fakeAPI, p, plan map[string]any) {
			delete(p, "force_nodes")
			plan["memory"] = map[string]any{"nodes": []any{}, "projection": obj(plan["memory"])["projection"]}
		}, nil, "the Go plan has no memory rows"},
		{"the host is not first", func(f *fakeAPI, p, plan map[string]any) { plan["host_node"] = "zone-2" }, nil, "host zone-2 is not the first of its memory rows"},
		{"workers of two kinds of memory", func(f *fakeAPI, p, plan map[string]any) {
			f.nodeExtra["zone-3"]["devices"] = []any{map[string]any{"name": "Vulkan0", "shares_system_memory": false}}
		}, nil, "are not of one kind"},
		{"an automatic placement over several nodes", func(f *fakeAPI, p, plan map[string]any) {
			delete(p, "force_nodes")
			delete(p, "tensor_split")
			delete(obj(obj(plan["memory"])["projection"]), "measured_at")
		}, nil, "the plan names no projection run"},
		{"no tensor_split", func(f *fakeAPI, p, plan map[string]any) { delete(p, "tensor_split") }, nil, "tensor_split has 0 weights for 3 forced nodes"},
		{"tensor_split adds up to 0", func(f *fakeAPI, p, plan map[string]any) { p["tensor_split"] = []any{0, 0, 0} }, nil, "tensor_split adds up to 0"},
		{"a negative weight", func(f *fakeAPI, p, plan map[string]any) { p["tensor_split"] = []any{1, -1, 1} }, nil, "is not a whole number of 0 or more"},
		{"placed on other nodes than forced", func(f *fakeAPI, p, plan map[string]any) {
			p["force_nodes"] = []any{"zone-2", "zone-1", "zone-4"}
		}, nil, "are not the forced nodes, the host first"},
		{"an unknown node", func(f *fakeAPI, p, plan map[string]any) { delete(f.platforms, "zone-1") }, nil, "the platform or the device of node zone-1 is not known"},
		{"a host that cannot host", func(f *fakeAPI, p, plan map[string]any) { f.nodeExtra["zone-1"]["capabilities"] = []string{} }, nil, "does not say that it can host"},
		{"a row without its need", func(f *fakeAPI, p, plan map[string]any) {
			delete(obj(list(obj(plan["memory"])["nodes"])[2]), "will_take_mib")
		}, nil, "no memory row (will_take_mib) for zone-3"},
		{"allow_tiers", func(f *fakeAPI, p, plan map[string]any) { p["allow_tiers"] = []any{"t"} }, nil, "setting allow_tiers"},
		{"no n_layer", nil, []string{}, "pass --n-layer beta=<GGUF block_count>"},
		{"host memory of unknown size", func(f *fakeAPI, p, plan map[string]any) {
			plan["host_memory"] = map[string]any{"counted": true, "size_unknown": true}
		}, nil, "count_host_memory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := zoneFleet(t)
			p := f.auto("beta", []int{14, 9, 9}, three...)
			if c.setup != nil {
				c.setup(f, p, f.plans["beta"])
			}
			args := []string{"make", "--api", url, "--profiles", "beta", "--build", "b1", "--apply"}
			if c.args == nil {
				args = append(args, "--n-layer", "beta=40")
			}
			code, out, errs := tool(t, args...)
			if code != 1 || !strings.Contains(out+errs, c.says) || f.imports != 0 {
				t.Fatalf("exit %d, imports %d, want a refusal saying %q:\n%s\n%s", code, f.imports, c.says, out, errs)
			}
		})
	}
	// counted host memory of a known size is in the host's row (hostTermOn)
	f, url := zoneFleet(t)
	f.auto("beta", []int{14, 9, 9}, three...)
	f.plans["beta"]["host_memory"] = map[string]any{"counted": true}
	makeGroup(t, url, "beta", "--n-layer", "beta=40")
	// but not on a host whose RAM is apart from its device
	f, url = zoneFleet(t)
	f.auto("beta", []int{14, 9, 9}, "gpu-1", "zone-1", "zone-2")
	f.plans["beta"]["host_memory"] = map[string]any{"counted": true}
	if code, out, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1", "--n-layer", "beta=40"); code != 1 || !strings.Contains(out+errs, "count_host_memory") {
		t.Fatalf("exit %d: %s %s", code, out, errs)
	}
}

// Every way a group twin's plan may stray from Go's is a difference, but
// for the ids of the group's nodes; a higher need is a note.
func TestGroupPlanDifferences(t *testing.T) {
	role := func(tp map[string]any, i int) map[string]any { return obj(list(obj(tp["script"])["roles"])[i]) }
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI, gp, tp, opts map[string]any)
		want string // "": equal
	}{
		{"as it is", func(f *fakeAPI, gp, tp, opts map[string]any) {}, ""},
		{"other nodes of the group", func(f *fakeAPI, gp, tp, opts map[string]any) {
			role(tp, 0)["node"], tp["host_node"], role(tp, 1)["node"] = "zone-5", "zone-5", "zone-4"
		}, ""},
		{"the twin queues", func(f *fakeAPI, gp, tp, opts map[string]any) { tp["action"] = "queue" }, "twin action"},
		{"the twin evicts", func(f *fakeAPI, gp, tp, opts map[string]any) { tp["victims"] = []any{map[string]any{}} }, "twin victims"},
		{"Go queues", func(f *fakeAPI, gp, tp, opts map[string]any) { gp["action"] = "queue" }, "Go action"},
		{"a worker less", func(f *fakeAPI, gp, tp, opts map[string]any) {
			sc := obj(tp["script"])
			sc["roles"] = list(sc["roles"])[:2]
		}, "parts (nodes)"},
		{"Go uses fewer nodes", func(f *fakeAPI, gp, tp, opts map[string]any) {
			m := obj(gp["memory"])
			m["nodes"] = list(m["nodes"])[:2]
		}, "parts (nodes)"},
		{"another worker count", func(f *fakeAPI, gp, tp, opts map[string]any) { opts["workers"] = 3 }, "parts (the twin's workers option"},
		{"a node twice", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 2)["node"] = role(tp, 1)["node"] }, "part 3: the node is used once"},
		{"a worker on another platform", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 2)["node"] = "gpu-1" }, "part 3: platform"},
		{"a worker's memory is not shared", func(f *fakeAPI, gp, tp, opts map[string]any) {
			f.nodeExtra["zone-4"] = map[string]any{"devices": []any{map[string]any{"name": "Vulkan0", "shares_system_memory": false}}}
			role(tp, 2)["node"] = "zone-4"
		}, "part 3: shared memory"},
		{"another group", func(f *fakeAPI, gp, tp, opts map[string]any) { opts["group_platform"] = cudaPlatform }, "platform (the group's)"},
		{"another split: not compared", func(f *fakeAPI, gp, tp, opts map[string]any) { opts["weight_2"], opts["weight_3"] = 10, 8 }, ""},
		{"a weight too few", func(f *fakeAPI, gp, tp, opts map[string]any) { delete(opts, "weight_3") }, "shares (one weight per part)"},
		{"Go's need rose", func(f *fakeAPI, gp, tp, opts map[string]any) {
			obj(list(obj(gp["memory"])["nodes"])[1])["will_take_mib"] = 6901
		}, "part 2: need (device MiB, the twin's option)"},
		{"less than stated", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 1)["device_mib"] = 6899 }, "part 2: need (device MiB, the twin's plan"},
		{"host RAM", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 0)["ram_mib"] = 1 }, "part 1: need (host RAM MiB)"},
		{"another build", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 1)["build"] = "b2" }, "roles[1].build"},
		{"the wrong role serves", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 1)["serves"] = true }, "part 2: serves"},
		{"the host's name", func(f *fakeAPI, gp, tp, opts map[string]any) { role(tp, 0)["name"] = "w0" }, "part 1: role"},
		{"hosted elsewhere", func(f *fakeAPI, gp, tp, opts map[string]any) { tp["host_node"] = "zone-5" }, "host_node is part 1 (twin)"},
		{"Go hosts on another part", func(f *fakeAPI, gp, tp, opts map[string]any) { gp["host_node"] = "zone-2" }, "Go's nodes"},
		{"no memory rows", func(f *fakeAPI, gp, tp, opts map[string]any) { gp["memory"] = map[string]any{} }, "Go memory rows"},
		{"no platform known", func(f *fakeAPI, gp, tp, opts map[string]any) {
			f.platforms["zone-1"], opts["group_platform"] = "", ""
		}, "part 1: platform"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := zoneFleet(t)
			f.auto("beta", []int{14, 9, 9}, "zone-1", "zone-2", "zone-3")
			makeGroup(t, url, "beta", "--n-layer", "beta=40")
			cl := &Client{Base: url}
			gp, err := cl.Plan(t.Context(), "beta")
			if err != nil {
				t.Fatal(err)
			}
			tp, err := cl.Plan(t.Context(), "beta--script")
			if err != nil {
				t.Fatal(err)
			}
			opts := maps.Clone(obj(f.profiles["beta--script"]["options"]))
			c.edit(f, gp, tp, opts)
			nodes, err := cl.NodeFacts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pc := compareGroupPlans("beta", gp, tp, opts, nodes, 0)
			var fields []string
			for _, d := range pc.Differences {
				fields = append(fields, d.Field)
			}
			if pc.Equal != (c.want == "") || (c.want != "" && !strings.Contains(strings.Join(fields, "\n"), c.want)) {
				t.Errorf("equal %v, differences %q, want %q", pc.Equal, fields, c.want)
			}
		})
	}
	// a named host stays the named one
	f, url := zoneFleet(t)
	f.auto("beta", []int{20, 6, 6}, "gpu-1", "zone-1", "zone-2")
	makeGroup(t, url, "beta")
	f.platforms["gpu-2"], f.nodeExtra["gpu-2"] = cudaPlatform, f.nodeExtra["gpu-1"]
	cl := &Client{Base: url}
	gp, _ := cl.Plan(t.Context(), "beta")
	tp, _ := cl.Plan(t.Context(), "beta--script")
	nodes, _ := cl.NodeFacts(t.Context())
	role(tp, 0)["node"], tp["host_node"] = "gpu-2", "gpu-2"
	if pc := compareGroupPlans("beta", gp, tp, obj(f.profiles["beta--script"]["options"]), nodes, 6729); pc.Equal || len(pc.Differences) != 1 || pc.Differences[0].Field != "part 1: the named host" {
		t.Errorf("another host: %+v", pc.Differences)
	}
}

// A peak on any node of the group raises the twin's need above the one it
// states: allowed, and plan and swap both print the stated need, the
// reserved one and the difference.
func TestGroupTwinFollowsPeaks(t *testing.T) {
	f, url := zoneFleet(t)
	f.auto("beta", []int{14, 9, 9}, "zone-1", "zone-2", "zone-3")
	makeGroup(t, url, "beta", "--n-layer", "beta=40")
	f.peaks = map[string]string{"zone-5": `{"role": "w1", "cycle_peak_mib": 7300}`}
	pc := planned(t, url, "beta")
	if !pc.Equal || len(pc.Notes) != 2 || !strings.Contains(pc.Notes[0], "part 2: the twin reserves 7300 MiB, 400 more than the stated need of 6900") {
		t.Fatalf("equal %v %+v, notes %q", pc.Equal, pc.Differences, pc.Notes)
	}

	f, url = zoneFleet(t)
	one := f.auto("beta", []int{1}, "zone-1")
	f.auto("gamma", []int{14, 9, 9}, "zone-1", "zone-2", "zone-3")["model"] = one["model"]
	makeGroup(t, url, "beta,gamma", "--n-layer", "gamma=40")
	quickHistory(t)
	f.loadOn = []string{"zone-1"}
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	if code, _, errs := runModelTest(t, url, file, "beta"); code != 0 {
		t.Fatal(errs)
	}
	plan := []string{"plan", "--api", url, "--profiles", "beta,gamma"}
	swap := []string{"swap", "--api", url, "--profiles", "beta,gamma", "--model-test", file}
	for _, args := range [][]string{plan, swap} {
		if code, out, errs := tool(t, args...); code != 0 || strings.Contains(out+errs, reservedMore) {
			t.Errorf("%s without a peak: exit %d: %s", args[0], code, errs)
		}
	}
	f.peaks = map[string]string{"zone-5": `{"role": "w1", "cycle_peak_mib": 7300}`}
	const says = "part 2: the twin reserves 7300 MiB, 400 more than the stated need of 6900: a peak seen on a node of the group"
	for _, args := range [][]string{plan, swap, append(swap, "--apply")} {
		code, out, errs := tool(t, args...)
		if code != 0 || strings.Count(errs, "  gamma: "+says+"\n") != 1 || strings.Contains(errs, "beta: part") || !strings.Contains(out, `"`+says+`"`) {
			t.Errorf("%v with a peak: exit %d: %s\n%s", args, code, errs, out)
		}
	}
	if kindOf(f.profiles["gamma"]) != "script" {
		t.Error("swap did not take the higher need")
	}
}

// launchCases are the shapes goGroupLaunch is held to: host (its device,
// its agent names it last), weights, layers, cluster settings.
type groupLaunchCase struct {
	name    string
	host    NodeFact
	weights []int64
	nLayer  int64
	over    map[string]any
	profile string // launchProfiles
}

var groupLaunchCases = []groupLaunchCase{
	{"host last", NodeFact{Device: "Vulkan0", HostLast: true}, []int64{14, 9, 9}, 40, map[string]any{}, "plain"},
	{"host first by setting", NodeFact{Device: "CUDA0", HostLast: true}, []int64{14, 9, 9}, 40, map[string]any{"host_device_first": true}, "everything"},
	{"an old agent", NodeFact{Device: "CUDA0"}, []int64{14, 9, 9}, 40, map[string]any{"worker_model_dir": true}, "own flags"},
	{"a share too small for the output layer", NodeFact{Device: "CUDA0", HostLast: true}, []int64{1, 50, 49}, 40, map[string]any{"worker_model_dir": true}, "plain"},
	{"no layer count", NodeFact{Device: "CUDA0", HostLast: true}, []int64{3, 1}, 0, map[string]any{"ctx_checkpoints_device": 0}, "a spare"},
	{"one node", NodeFact{Device: "Vulkan0", HostLast: true}, []int64{1}, 0, map[string]any{"worker_model_dir": true}, "plain"},
}

// goGroupLaunch renders what Go launches on a split: the scheduler's host
// spec and worker request through the real agent launch manager.
func TestGoGroupLaunchIsTheAgents(t *testing.T) {
	for _, c := range groupLaunchCases {
		t.Run(c.name, func(t *testing.T) {
			p, settings := launchProfiles[c.profile], goSettings(c.over)
			ctx, _ := num(canonNumber(p["ctx"]))
			roles, env, err := goGroupLaunch(p, ctx, canonNumbers(settings), c.weights, c.host, c.nLayer)
			if err != nil {
				t.Fatal(err)
			}
			if len(roles) != len(c.weights) {
				t.Fatalf("%d roles", len(roles))
			}
			root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
			host := agentrender.Node{ID: "host", Bind: "192.0.2.50", CUDA: c.host.Device == "CUDA0", Device: agentproto.Device{Name: c.host.Device}}
			cfg := &config.Config{Defaults: config.DefaultDefaults(), Logs: config.DefaultLogs()}
			d := &cfg.Defaults
			ints := func(k string) int { v, _ := num(canonNumber(settings[k])); return int(v) }
			d.WorkerModelDir, d.HostDeviceFirst = settings["worker_model_dir"].(bool), settings["host_device_first"].(bool)
			d.CtxCheckpointsDevice = ints("ctx_checkpoints_device")
			cp := core.Profile{Name: "p", Kind: core.KindLlama, Model: str(p["model"]), Ctx: int(ctx), KVQuant: str(p["kv_quant"])}
			cp.FlashAttn, _ = p["flash_attn"].(bool)
			if v, ok := p["parallel"].(int); ok {
				cp.Parallel = v
			}
			for _, a := range list(p["extra_args"]) {
				cp.ExtraArgs = append(cp.ExtraArgs, str(a))
			}
			pl := core.Placement{Host: "host"}
			back := map[string]string{}
			for i, w := range c.weights {
				id, addr := core.NodeID("host"), "192.0.2.50:50052"
				if i > 0 {
					id, addr = core.NodeID(fmt.Sprintf("w%d", i)), fmt.Sprintf("192.0.2.%d:50052", 60+i)
					back[addr] = fmt.Sprintf("{addr:w%d}", i)
				}
				pl.Nodes, pl.TensorSplit = append(pl.Nodes, core.PlacedNode{ID: id, Addr: addr, BudgetMiB: 9000}), append(pl.TensorSplit, int(w))
			}
			spec := scheduler.HostSpecFor(cfg, cp, pl, scheduler.HostSpecFacts{CanHostDeviceLast: func(core.NodeID) bool { return c.host.HostLast },
				OutputLayer: func(*core.Profile) (scheduler.OutputLayer, error) {
					return scheduler.OutputLayer{Layers: int(c.nLayer)}, nil
				}})
			spec.APIKey = "a-key-of-at-least-sixteen"
			if err := root.ModelFile(host.ID, cp.Model); err != nil {
				t.Fatal(err)
			}
			got, refused := root.Launch(host, pool.HostLaunchRequest("ln-1", "", spec))
			if refused != "" {
				t.Fatal(refused)
			}
			if want := placeholders(t, got.Args, cp.Model, back); !slices.Equal(roles[0], want) {
				t.Errorf("host\nthe tool  %q\nthe agent %q", roles[0], want)
			}
			for k, v := range env {
				if !slices.Contains(got.Env, k+"="+v) {
					t.Errorf("the agent's environment %q lacks %s=%s", got.Env, k, v)
				}
			}
			for i := 1; i < len(roles); i++ {
				w := agentrender.Node{ID: fmt.Sprintf("w%d", i), Bind: fmt.Sprintf("192.0.2.%d", 60+i), Device: agentproto.Device{Name: "Vulkan0"}}
				got, refused := root.Launch(w, pool.WorkerLaunchRequest("ln-2", "", "", scheduler.WorkerTarget{}, d.WorkerModelDir))
				if refused != "" {
					t.Fatal(refused)
				}
				if want := placeholders(t, got.Args, cp.Model, back); !slices.Equal(roles[i], want) || got.Program != agentproto.ProgramRPCServer {
					t.Errorf("worker %d\nthe tool  %q\nthe agent %q (%s)", i, roles[i], want, got.Program)
				}
			}
		})
	}
}

// placeholders puts back the placeholders the agent's values fill.
func placeholders(t *testing.T, args []string, model string, addrs map[string]string) []string {
	out := slices.Clone(args)
	for j := 0; j+1 < len(out); j++ {
		switch out[j] {
		case "--host":
			out[j+1] = "{bind}"
		case "--port":
			out[j+1] = "{port}"
		case "--api-key-file":
			out[j+1] = "{keyfile}"
		case "--model-dir":
			out[j+1] = "{models}"
		case "--rpc":
			for a, p := range addrs {
				out[j+1] = strings.ReplaceAll(out[j+1], a, p)
			}
		case "-m":
			if !strings.HasSuffix(strings.ReplaceAll(out[j+1], `\`, "/"), "/"+model) {
				t.Fatalf("model path %s", out[j+1])
			}
			out[j+1] = "{file:" + model + "}"
		}
	}
	return out
}

// A made group twin launches, by its own script's plan, what Go launches,
// for the same profiles and settings; and every stray word is a difference.
func TestMadeGroupTwinPlansGoLaunch(t *testing.T) {
	for name, extra := range launchProfiles {
		for i, over := range append(slices.Clone(launchSettings), map[string]any{"host_device_first": true}) {
			for _, nodes := range [][]string{{"zone-1", "zone-2", "zone-3"}, {"gpu-1", "zone-2", "zone-3"}, {"zone-4"}} {
				f, url := zoneFleet(t)
				f.settings = goSettings(over)
				p := f.auto("beta", []int{14, 9, 9}[:len(nodes)], nodes...)
				for _, k := range []string{"kv_quant", "flash_attn", "extra_args"} {
					delete(p, k)
				}
				maps.Copy(p, extra)
				f.plans["beta"]["ctx"] = p["ctx"]
				argv := list(obj(f.runs[1])["argv"])
				argv[1], argv[3] = p["model"], fmt.Sprint(p["ctx"])
				makeGroup(t, url, "beta", "--n-layer", "beta=40")
				if pc := planned(t, url, "beta"); !pc.Equal {
					t.Errorf("%s, settings %d, %v: %+v", name, i, nodes, pc.Differences)
				}
			}
		}
	}

	f, url := zoneFleet(t)
	f.auto("beta", []int{14, 9, 9}, "zone-1", "zone-2", "zone-3")
	makeGroup(t, url, "beta", "--n-layer", "beta=40")
	cl := &Client{Base: url}
	gp, _ := cl.Plan(t.Context(), "beta")
	nodes, _ := cl.NodeFacts(t.Context())
	for _, c := range []struct {
		name string
		edit func(roles []any)
		want string
	}{
		{"", func([]any) {}, ""},
		{"the host's split", func(r []any) {
			a := list(obj(r[0])["args"])
			for i := range a {
				if a[i] == "--tensor-split" {
					a[i+1] = "1,1,1"
				}
			}
		}, "launch of part 1: argv["},
		{"a worker's argument", func(r []any) { obj(r[2])["args"] = append(list(obj(r[2])["args"]), "--cache") }, "launch of part 3: argv["},
		{"a worker's program", func(r []any) { obj(r[1])["program"] = "llama-server" }, "launch of part 2: program"},
		{"the host's environment", func(r []any) { obj(r[0])["env"] = map[string]any{} }, "launch of part 1: env LLAMA_RPC_FILE_LOAD"},
		{"a worker's environment", func(r []any) { obj(r[1])["env"] = map[string]any{"X": "1"} }, "launch of part 2: env X"},
	} {
		tp, err := cl.Plan(t.Context(), "beta--script")
		if err != nil {
			t.Fatal(err)
		}
		c.edit(list(obj(tp["script"])["roles"]))
		d := groupLaunchDiffs(f.profiles["beta"], gp, tp, obj(f.profiles["beta--script"]["options"]), canonNumbers(f.settings), nodes)
		if (c.want == "") != (len(d) == 0) || (c.want != "" && !strings.Contains(fmt.Sprint(d), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, d, c.want)
		}
	}
	// a setting that cannot be read is a difference, never a default
	s := canonNumbers(goSettings(nil))
	delete(s, "host_device_first")
	tp, _ := cl.Plan(t.Context(), "beta--script")
	if d := groupLaunchDiffs(f.profiles["beta"], gp, tp, obj(f.profiles["beta--script"]["options"]), s, nodes); len(d) != 1 || !strings.Contains(fmt.Sprint(d), "host_device_first") {
		t.Errorf("without host_device_first: %v", d)
	}
	// a twin without a weight for each part is not compared with a guess
	o := maps.Clone(obj(f.profiles["beta--script"]["options"]))
	delete(o, "weight_3")
	if d := groupLaunchDiffs(f.profiles["beta"], gp, tp, o, canonNumbers(f.settings), nodes); len(d) != 1 || d[0].Field != "launch (the twin's split)" {
		t.Errorf("a weight too few: %v", d)
	}
}

// One model end to end: its profiles' twins made in one call, one test of
// one of them, and all swapped on it, the fill reserve on; then the way
// back.
func TestGroupTwinsSwapOnAModelTest(t *testing.T) {
	setup := func(t *testing.T) (*fakeAPI, string, string) {
		f, url := zoneFleet(t)
		f.settings = goSettings(map[string]any{"fill_reserve_kib_per_token": 8, "worker_model_dir": true})
		one := f.auto("beta", []int{1}, "zone-1")
		two := f.auto("gamma", []int{14, 9, 9}, "zone-1", "zone-2", "zone-3")
		two["model"] = one["model"]
		makeGroup(t, url, "beta,gamma", "--n-layer", "gamma=40")
		return f, url, filepath.Join(t.TempDir(), "tests.jsonl")
	}
	swap := func(url, file string, more ...string) (int, string, string) {
		return tool(t, append([]string{"swap", "--api", url, "--profiles", "beta,gamma", "--model-test", file}, more...)...)
	}

	f, url, file := setup(t)
	f.loadOn = []string{"zone-1"}
	if code, _, errs := runModelTest(t, url, file, "beta"); code != 0 {
		t.Fatal(errs)
	}
	f.busy("zone-1") // the test's node is taken: any other will do
	code, out, errs := swap(url, file, "--apply")
	if code != 0 || f.loads != 1 {
		t.Fatalf("swap: exit %d, loads %d: %s\n%s", code, f.loads, errs, out)
	}
	if strings.Count(errs, "WARNING") != 1 || !strings.Contains(errs, "WARNING: gamma runs on 3 nodes, but its model was tested on one node only (zone-1)") {
		t.Errorf("warnings: %s", errs)
	}
	for _, n := range []string{"beta", "gamma"} {
		if kindOf(f.profiles[n]) != "script" || kindOf(f.profiles[n+"--llama"]) != "llama" || f.profiles[n+"--script"] != nil {
			t.Fatalf("%s not swapped", n)
		}
	}
	if code, _, errs := tool(t, "unswap", "--api", url, "--profiles", "beta,gamma", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	if d := str(f.profiles["gamma--script"]["description"]); !strings.Contains(d, "(group-split.star, ") {
		t.Errorf("after unswap: %q", d)
	}

	t.Run("a test on a split covers all, without a warning", func(t *testing.T) {
		f, url, file := setup(t)
		f.loadOn = []string{"zone-1", "zone-2", "zone-3"}
		if code, _, errs := runModelTest(t, url, file, "gamma"); code != 0 {
			t.Fatal(errs)
		}
		if code, _, errs := swap(url, file); code != 0 || strings.Contains(errs, "WARNING") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("another host platform needs its own test", func(t *testing.T) {
		f, url, file := setup(t)
		f.loadOn = []string{"zone-1"}
		if code, _, errs := runModelTest(t, url, file, "beta"); code != 0 {
			t.Fatal(errs)
		}
		m := f.profiles["beta"]["model"]
		f.auto("delta", []int{20, 6, 6}, "gpu-1", "zone-1", "zone-2")["model"] = m
		list(obj(f.runs[len(f.runs)-1])["argv"])[1] = m
		makeGroup(t, url, "delta")
		code, out, errs := tool(t, "swap", "--api", url, "--profiles", "delta", "--model-test", file)
		if code != 1 || !strings.Contains(out+errs, "delta is planned on gpu-1, platform "+cudaPlatform) {
			t.Fatalf("exit %d: %s\n%s", code, out, errs)
		}
	})
	t.Run("an edited script loses its gates", func(t *testing.T) {
		f, url, _ := setup(t)
		tw := f.profiles["gamma--script"]
		tw["script"] = strings.Replace(str(tw["script"]), "KNOWN = [", "KNOWN = [ ", 1)
		cfg, err := (&Client{Base: url}).ConfigNow(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := splitPeaksGate(cfg, "gamma"); err == nil || !strings.Contains(err.Error(), "fill reserve is on") {
			t.Errorf("splitPeaksGate: %v", err)
		}
		if learnsOnEveryRole(tw) == "" {
			t.Error("learnsOnEveryRole takes an edited script")
		}
	})
}

// isGroupSplit is true for the script with any CL table, and for nothing
// else.
func TestIsGroupSplit(t *testing.T) {
	src := profiles.GroupSplit
	for name, c := range map[string]struct {
		src  string
		want bool
	}{
		"as it is":       {src, true},
		"another table":  {strings.Replace(src, `"ctx_checkpoints": 32,`, `"ctx_checkpoints": 7,`, 1), true},
		"split.star":     {profiles.Split, false},
		"single.star":    {profiles.Single, false},
		"another option": {strings.Replace(src, `"group_platform")`, `"platform")`, 1), false},
		"a line more":    {src + "\n", false},
		"no table":       {"def plan(req, fleet):\n    pass\n", false},
		"empty":          {"", false},
	} {
		if got := isGroupSplit(c.src); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// swapWarnings of a named host, on its node and on another.
func TestSwapWarningsOfANamedHost(t *testing.T) {
	twin := map[string]any{"script": profiles.GroupSplit, "options": map[string]any{"host": "gpu-1", "workers": 2}}
	mt := &ModelTest{Nodes: []string{"gpu-1", "zone-1", "zone-2"}, Platform: cudaPlatform}
	obj(twin["options"])["group_platform"] = vulkanPlatform
	platforms := map[string]string{"gpu-1": cudaPlatform, "gpu-2": cudaPlatform, "zone-1": vulkanPlatform, "zone-2": vulkanPlatform}
	other := &ModelTest{Nodes: []string{"gpu-1", "gpu-2"}, Platform: cudaPlatform}
	if w := swapWarnings("beta", twin, other, "gpu-1", platforms); len(w) != 1 || !strings.Contains(w[0], "tested with a worker on node gpu-2") {
		t.Errorf("workers of another platform: %v", w)
	}
	if w := swapWarnings("beta", twin, mt, "gpu-1", platforms); len(w) != 0 {
		t.Errorf("the tested host: %q", w)
	}
	for _, node := range []string{"gpu-2", "zone-1"} { // a worker's node was not tested as a host
		if w := swapWarnings("beta", twin, mt, node, platforms); len(w) != 1 || !strings.Contains(w[0], "beta runs on node "+node+", but its model was tested on node gpu-1 ") {
			t.Errorf("%s: %q", node, w)
		}
	}
}

// The host RAM a twin states is what Go wants free there before it hosts,
// for a host with memory of its own that Go chooses at load; anything the
// projection run cannot say whole is the operator's to give.
func TestHostRAM(t *testing.T) {
	const known = 273 + 1280 + 55 + 1 + 1024 + 4096 // resident, lazy at most host_lazy_resident_mib, compute, output, overhead, reserve
	extra := func(a ...any) func(f *fakeAPI, p map[string]any) {
		return func(f *fakeAPI, p map[string]any) { p["extra_args"] = a }
	}
	set := func(k string, v any) func(f *fakeAPI, p map[string]any) {
		return func(f *fakeAPI, p map[string]any) { f.settings[k] = v }
	}
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI, p map[string]any)
		args []string
		want int64  // 0: no ram_mib option
		says string // a refusal
	}{
		{"known", nil, nil, known, ""},
		{"more, by the operator", nil, []string{"--host-ram", "beta=9000"}, 9000, ""},
		{"less, by the operator: Go's stays", nil, []string{"--host-ram", "beta=100"}, known, ""},
		{"the overhead setting", set("host_overhead_mib", 2024), nil, known + 1000, ""},
		{"the lazy setting", set("host_lazy_resident_mib", 280), nil, known - 1000, ""},
		{"no lazy reads by the setting", set("host_no_mmap", true), nil, known - 1280 + 10987, ""},
		{"no lazy reads by an argument", extra("--no-mmap"), nil, known - 1280 + 10987, ""},
		{"a load mode", extra("--load-mode", "none"), nil, known - 1280 + 10987, ""},
		{"a setting not there", func(f *fakeAPI, p map[string]any) { delete(f.settings, "host_overhead_mib") }, nil, 0, "host_overhead_mib"},
		{"n-gram speculation only", extra("--spec-type", "ngram-mod"), nil, known, ""},
		{"a draft in the model", extra("--spec-type", "ngram-mod,draft-mtp"), nil, 0, "pass --host-ram beta=<MiB>, at least that"},
		{"the same, joined", extra("--spec-type=draft-mtp", "-t", "6"), nil, 0, "pass --host-ram beta=<MiB>, at least that"},
		{"a draft, too little given", extra("--spec-type", "draft-mtp"), []string{"--host-ram", "beta=6000"}, 0, "Go wants 6729 MiB free on gpu-1"},
		{"a draft, given", extra("--spec-type", "draft-mtp"), []string{"--host-ram", "beta=8192"}, 8192, ""},
		{"context in host memory", extra("--no-kv-offload"), nil, 0, "pass --host-ram"},
		{"a draft model", extra("-md", "draft.gguf"), []string{"--host-ram", "beta=8192"}, 0, "a draft model (extra_args -md)"},
		{"forced, the host named: Go checks none", func(f *fakeAPI, p map[string]any) {
			p["force_nodes"], p["tensor_split"], p["host"] = []any{"gpu-1", "zone-1", "zone-2"}, []any{20, 6, 6}, "node"
		}, nil, 0, ""},
		{"the same with --host-ram", func(f *fakeAPI, p map[string]any) {
			p["force_nodes"], p["tensor_split"], p["host"] = []any{"gpu-1", "zone-1", "zone-2"}, []any{20, 6, 6}, "node"
		}, []string{"--host-ram", "beta=8192"}, 0, "Go checks no host RAM"},
		{"forced, the host chosen at load", func(f *fakeAPI, p map[string]any) {
			p["force_nodes"], p["tensor_split"] = []any{"zone-1", "gpu-1", "zone-2"}, []any{6, 20, 6}
		}, nil, known, ""},
		{"margin_refuses on", set("margin_refuses", true), nil, 0, "margin_refuses is on"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := zoneFleet(t)
			p := f.automatic("beta", []int{20, 6, 6}, "gpu-1", "zone-1", "zone-2")
			if c.edit != nil {
				c.edit(f, p)
			}
			code, out, errs := tool(t, append([]string{"make", "--api", url, "--profiles", "beta", "--build", "b1", "--apply"}, c.args...)...)
			if (code == 0) != (c.says == "") || !strings.Contains(out+errs, c.says) {
				t.Fatalf("exit %d, want %q: %s\n%s", code, c.says, out, errs)
			}
			if c.says != "" {
				return
			}
			got, _ := num(canon(obj(f.profiles["beta--script"]["options"])["ram_mib_1"]))
			if got != c.want {
				t.Errorf("ram_mib_1 %d, want %d", got, c.want)
			}
			if pc := planned(t, url, "beta"); !pc.Equal || (got > known) != (len(pc.Notes) > 0 && c.edit == nil) && c.edit == nil {
				t.Errorf("plan: %+v notes %v", pc.Differences, pc.Notes)
			}
			// a refresh keeps the figure, the operator's too
			if code, out, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "beta", "--build", "b1"); code != 0 || !strings.Contains(out, "unchanged") {
				t.Errorf("refresh: exit %d %s %s", code, out, errs)
			}
		})
	}
	// a shared-memory host states none, and a twin that states too little, or
	// some where Go wants none, differs
	f, url := zoneFleet(t)
	f.auto("beta", []int{20, 6, 6}, "gpu-1", "zone-1", "zone-2")
	f.auto("gamma", []int{1}, "gpu-1")
	f.auto("delta", []int{20, 6}, "zone-1", "zone-2")
	makeGroup(t, url, "beta,gamma,delta")
	if o := obj(f.profiles["delta--script"]["options"]); o["ram_mib_1"] != nil {
		t.Errorf("a shared-memory host states %v MiB", o["ram_mib_1"])
	}
	for name, k := range map[string]string{"beta": "ram_mib_1", "gamma": "ram_mib"} {
		if pc := planned(t, url, name); !pc.Equal {
			t.Errorf("%s: %+v", name, pc.Differences)
		}
		o := obj(f.profiles[name+"--script"]["options"])
		o[k] = known - 1
		if pc := planned(t, url, name); len(pc.Differences) != 1 || !strings.Contains(pc.Differences[0].Field, "host RAM MiB") {
			t.Errorf("%s with too little: %+v", name, pc.Differences)
		}
	}
	// Go wants more now: the plan differs until a refresh
	for name, k := range map[string]string{"beta": "ram_mib_1", "gamma": "ram_mib"} {
		obj(f.profiles[name+"--script"]["options"])[k] = known
	}
	f.settings["host_overhead_mib"] = 2024
	if pc := planned(t, url, "beta"); pc.Equal {
		t.Error("a larger host_overhead_mib is no difference")
	}
	if code, out, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "beta,gamma", "--build", "b1", "--apply"); code != 0 {
		t.Fatalf("refresh: exit %d %s %s", code, out, errs)
	}
	for _, name := range []string{"beta", "gamma"} {
		if pc := planned(t, url, name); !pc.Equal {
			t.Errorf("%s refreshed: %+v", name, pc.Differences)
		}
	}
	f.settings["host_overhead_mib"] = 1024 // as delta was made
	o := obj(f.profiles["delta--script"]["options"])
	o["ram_mib_1"], o["ram_mib_2"] = 0, 5
	if pc := planned(t, url, "delta"); len(pc.Differences) != 1 || !strings.Contains(pc.Differences[0].Field, "part 2: need (host RAM MiB)") {
		t.Errorf("a worker with host RAM: %+v", pc.Differences)
	}
	f.runs = nil
	if pc := planned(t, url, "gamma"); !slices.ContainsFunc(pc.Differences, func(d PlanDiff) bool { return d.Field == "the host RAM Go wants" }) {
		t.Errorf("without its run: %+v", pc.Differences)
	}
}
