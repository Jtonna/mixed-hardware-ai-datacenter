package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// The host: server twins: make, plan and swap for a profile with
// llama-server on the scheduler's machine and rpc-server on its forced
// nodes, here three shared-memory nodes.

var serverNodes = []string{"node-1", "node-2", "node-3"}

func serverProfile() map[string]any {
	return map[string]any{"model": "served.gguf", "ctx": 32768, "kv_quant": "q8_0", "flash_attn": true, "host": "server",
		"force_nodes": []any{"node-1", "node-2", "node-3"}, "tensor_split": []any{34, 33, 33}, "stage": "production"}
}

var serverNeeds = []int{6100, 6000, 5900}

// serverGoPlan is a host: server Go plan: the forced nodes with their
// shares and no role, host server, no host node, the host's budget on the
// scheduler's machine.
func serverGoPlan() map[string]any {
	var pl, rows []any
	for i, n := range serverNodes {
		pl = append(pl, map[string]any{"id": n, "share": []float64{0.34, 0.33, 0.33}[i], "budget_mib": 11800})
		rows = append(rows, map[string]any{"id": n, "will_take_mib": serverNeeds[i], "shared": true})
	}
	return map[string]any{"action": "start", "ctx": 32768, "host": "server", "host_node": "", "victims": []any{},
		"placement": pl, "memory": map[string]any{"nodes": rows},
		"host_room": map[string]any{"machine": "scheduler", "known": true, "this_mib": 1536, "fits": true}}
}

// serverTwinPlan is the plan report of the twin make writes (script.go):
// the scheduler's machine first as the host, the nodes as helpers.
func serverTwinPlan(hostRAM int) map[string]any {
	pl := []any{map[string]any{"id": "scheduler", "role": "host", "share": 1}}
	roles := []any{map[string]any{"name": "host", "node": "scheduler", "build": "b1", "device_mib": 0, "ram_mib": hostRAM, "serves": true}}
	for i, n := range serverNodes {
		pl = append(pl, map[string]any{"id": n, "role": "helper", "share": 0})
		roles = append(roles, map[string]any{"name": fmt.Sprintf("w%d", i+1), "node": n, "build": "b1", "device_mib": serverNeeds[i], "ram_mib": 0, "serves": false})
	}
	return map[string]any{"action": "start", "victims": []any{}, "host_node": "scheduler", "placement": pl,
		"memory":    map[string]any{"nodes": []any{}},
		"host_room": map[string]any{"machine": "scheduler", "known": true, "this_mib": hostRAM, "fits": true},
		"script":    map[string]any{"engines": map[string]any{"llama": "b1"}, "roles": roles}}
}

func serverFleet(t *testing.T) (*fakeAPI, string) {
	f, url := fleet(t)
	f.profiles["gamma"] = serverProfile()
	f.plans["gamma"] = serverGoPlan()
	f.plans["gamma--script"] = serverTwinPlan(1536)
	return f, url
}

func TestMakeServerHostedTwin(t *testing.T) {
	f, url := serverFleet(t)
	code, out, errs := tool(t, "make", "--api", url, "--profiles", "gamma", "--build", "b1", "--apply")
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	if !strings.Contains(out, "ready_timeout_s left out: the script computes Go's load timeout") {
		t.Errorf("no note on the timeout:\n%s", out)
	}
	tw := f.profiles["gamma--script"]
	want := map[string]any{"model": "served.gguf", "ctx": 32768.0, "kv_quant": "q8_0", "flash_attn": true, "host_ram_mib": 1536.0,
		"node_1": "node-1", "node_2": "node-2", "node_3": "node-3", "weight_1": 34.0, "weight_2": 33.0, "weight_3": 33.0,
		"device_mib_1": 6100.0, "device_mib_2": 6000.0, "device_mib_3": 5900.0}
	if got := canon(obj(tw["options"])); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("options\n got %v\nwant %v", got, want)
	}
	src := str(tw["script"])
	if !strings.Contains(src, "server_args") || !strings.Contains(src, `"worker_model_dir": True,`) || !strings.Contains(src, `"models_dir": MODELS,`) {
		t.Errorf("the twin's script is not server_hosted.star with the live CL table")
	}
	if !strings.Contains(str(tw["description"]), "server_hosted.star") {
		t.Errorf("description %q", tw["description"])
	}
	b, _ := json.Marshal(map[string]any{"profiles": f.profiles})
	doc, err := config.ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }}); err != nil {
		t.Fatalf("the configuration does not build: %v", err)
	}

	// plan: equal, then a host RAM figure that moved and a worker in another place
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "gamma")
	res := decode[PlanOut](t, out)
	if code != 0 || !res.Equal {
		t.Fatalf("plan: exit %d %+v", code, res)
	}
	obj(f.plans["gamma"]["host_room"])["this_mib"] = 2048
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "gamma")
	if res = decode[PlanOut](t, out); code != 1 || len(res.Profiles[0].Differences) != 1 || res.Profiles[0].Differences[0].Field != "host RAM on the scheduler's machine (MiB)" {
		t.Fatalf("plan: exit %d %+v", code, res.Profiles[0].Differences)
	}
	f.plans["gamma"] = serverGoPlan()
	// a twin that serves from one of the forced nodes
	tp := serverTwinPlan(1536)
	tp["host_node"] = "node-1"
	obj(list(tp["placement"])[0])["id"] = "node-1"
	obj(list(obj(tp["script"])["roles"])[0])["node"] = "node-1"
	f.plans["gamma--script"] = tp
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "gamma")
	if res = decode[PlanOut](t, out); code != 1 || !slices.ContainsFunc(res.Profiles[0].Differences, func(d PlanDiff) bool { return d.Field == "the serving role on a forced node" }) {
		t.Fatalf("plan: exit %d %+v", code, res.Profiles[0].Differences)
	}
}

func TestMakeServerHostedOneNode(t *testing.T) {
	f, url := fleet(t)
	p := serverProfile()
	p["force_nodes"], p["load_timeout"] = []any{"node-1"}, "7m"
	delete(p, "tensor_split")
	gp := serverGoPlan()
	gp["placement"] = []any{map[string]any{"id": "node-1", "share": 1, "budget_mib": 11800}}
	gp["memory"] = map[string]any{"nodes": []any{map[string]any{"id": "node-1", "will_take_mib": 9000, "shared": true}}}
	delete(gp, "host_room")
	f.profiles["gamma"], f.plans["gamma"] = p, gp
	code, out, errs := tool(t, "make", "--api", url, "--profiles", "gamma", "--build", "b1", "--apply")
	if code != 0 || !strings.Contains(out, "host_ram_mib 0: the Go plan counts no host memory") {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	o := obj(f.profiles["gamma--script"]["options"])
	if fmt.Sprintf("%v %v %v %v", o["node_1"], o["device_mib_1"], o["host_ram_mib"], o["ready_timeout_s"]) != "node-1 9000 0 420" || o["weight_1"] != nil {
		t.Fatalf("options %v", o)
	}
	// the twin's plan: the whole model on the one node
	tp := serverTwinPlan(0)
	tp["placement"], tp["host_room"] = list(tp["placement"])[:2], nil
	sc := obj(tp["script"])
	sc["roles"] = list(sc["roles"])[:2]
	obj(list(sc["roles"])[1])["device_mib"] = 9000
	f.plans["gamma--script"] = tp
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "gamma")
	if res := decode[PlanOut](t, out); code != 0 || !res.Equal {
		t.Fatalf("plan: exit %d %+v", code, res.Profiles[0].Differences)
	}
}

func TestMakeServerHostedRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI)
		says  string
	}{
		{"no force_nodes", func(f *fakeAPI) {
			delete(f.profiles["gamma"], "force_nodes")
			delete(f.profiles["gamma"], "tensor_split")
		}, "an automatic placement is chosen at load time"},
		{"no tensor_split", func(f *fakeAPI) { delete(f.profiles["gamma"], "tensor_split") }, "tensor_split has 0 weights for 3 forced nodes"},
		{"Go hosts on a node", func(f *fakeAPI) { f.plans["gamma"]["host"], f.plans["gamma"]["host_node"] = "node", "node-1" }, `the Go plan hosts on "node"`},
		{"layers on the scheduler's machine", func(f *fakeAPI) { obj(list(f.plans["gamma"]["placement"])[0])["local"] = true }, "places layers on the scheduler's machine"},
		{"another order", func(f *fakeAPI) {
			pl := list(f.plans["gamma"]["placement"])
			pl[0], pl[1] = pl[1], pl[0]
		}, "does not place the profile on its forced nodes in order, hosted on the scheduler's machine"},
		{"a share not the weight", func(f *fakeAPI) { obj(list(f.plans["gamma"]["placement"])[0])["share"] = 0.5 }, "gives node-1 a share of 0.5"},
		// review M7: Go's host figure would rise after the first load
		{"Go's host figure not known yet", func(f *fakeAPI) { f.plans["gamma"]["host_memory"] = map[string]any{"size_unknown": true} }, "load gamma once under Go, then make"},
		{"engine_settings differ", func(f *fakeAPI) {
			f.engineSettings = map[string]any{"llama": map[string]any{"ctx_checkpoints": 8}}
		}, "engine_settings.llama.ctx_checkpoints is 8, the setting the Go path reads is 32"},
		{"engine_settings set models_dir", func(f *fakeAPI) {
			f.engineSettings = map[string]any{"llama": map[string]any{"models_dir": "/elsewhere"}}
		}, "engine_settings.llama.models_dir is /elsewhere"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := serverFleet(t)
			c.setup(f)
			code, out, errs := tool(t, "make", "--api", url, "--profiles", "gamma", "--build", "b1")
			if code != 1 || !strings.Contains(out+errs, c.says) {
				t.Fatalf("exit %d, want 1 saying %q:\n%s\n%s", code, c.says, out, errs)
			}
		})
	}
	t.Run("engine_settings equal to the settings", func(t *testing.T) {
		f, url := serverFleet(t)
		f.engineSettings = map[string]any{"llama": map[string]any{"ctx_checkpoints": 32, "other_key": 1}}
		if code, out, errs := tool(t, "make", "--api", url, "--profiles", "gamma", "--build", "b1"); code != 0 {
			t.Fatalf("exit %d:\n%s\n%s", code, out, errs)
		}
	})
}

// A host: server twin has its host role on the scheduler's machine, RAM
// only: the static-needs gate applies even with no shared-memory node.
func TestSwapServerHostedNeedsGate(t *testing.T) {
	f, url := fleet(t)
	rec := proven(t, f, url, operatorPass...)
	f.plans["alpha"]["host"] = "server"
	code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
	if code == 0 || !strings.Contains(errs, "needing system memory on the scheduler's machine (RAM only) with static needs") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// with the flag the gate lets it through with a note (the swap itself
	// then stops at its plan re-check: this fixture's Go plan is not a
	// server one's)
	c := &Client{Base: url}
	ex, err := c.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var r SwapResult
	if err := staticNeedsGate(context.Background(), c, ex, "alpha", true, &r); err != nil || len(r.Notes) != 1 || !strings.Contains(r.Notes[0], "scheduler's machine") {
		t.Fatalf("%v %v", err, r.Notes)
	}
}

// TestNodeCaptureOfAServerHost (finding a): a Go instance hosted on the
// scheduler's machine lists only its workers; its host's node file, from
// that machine and labelled with its node id, is read in and checked
// against the status command, so compare measures the host too.
func TestNodeCaptureOfAServerHost(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	hf, wf := nodeFilesOn(t, "programs/0.1.13/linux-amd64-vulkan", hostEnv, "scheduler", "node-1")
	f.insts["alpha"] = map[string]any{"profile": "alpha", "state": "ready", "host": "server",
		"nodes": []any{map[string]any{"id": "node-1"}},
		"cmd":   renderCommand(append(hostArgv("/opt/rel")[:21], "--api-key", "{key}", hostArgv("")[23], hostArgv("")[24]))}
	capture := func() (int, string) {
		code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "a.cap"), "--from-node-file", hf, "--from-node-file", wf)
		return code, errs
	}
	if code, errs := capture(); code != 1 || !strings.Contains(errs, "names no local node") {
		t.Fatalf("no local node in the status: exit %d: %s", code, errs)
	}
	f.viewNodes = []map[string]any{{"id": "node-1", "local": false}, {"id": "scheduler", "local": true}}
	if code, errs := capture(); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	c, _ := readCapture(filepath.Join(dir, "a.cap"))
	if !c.Checked || len(c.Roles) != 2 || c.Roles[1].Node != "scheduler" || c.Roles[1].Role != "host" || c.Roles[1].Env == nil {
		t.Fatalf("capture %+v", c)
	}
	// a host file from another machine is still refused
	hf2, _ := nodeFilesOn(t, "programs/0.1.13/linux-amd64-vulkan", hostEnv, "node-7", "node-1")
	code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "b.cap"), "--from-node-file", hf2, "--from-node-file", wf)
	if code != 1 || !strings.Contains(errs, "the instance runs on node-1, scheduler") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}
