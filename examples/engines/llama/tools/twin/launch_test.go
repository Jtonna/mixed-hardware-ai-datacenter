package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/pool"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
)

// quickHistory makes a test wait no time for an event that never comes.
func quickHistory(t *testing.T) {
	old := historyWait
	historyWait = 0
	t.Cleanup(func() { historyWait = old })
}

var launchProfiles = map[string]map[string]any{
	"plain":      {"model": "a.gguf", "ctx": 8192},
	"everything": {"model": "sub/b.gguf", "ctx": 65536, "parallel": 3, "kv_quant": "q8_0", "flash_attn": true, "extra_args": []any{"--chat-template-kwargs", `{"enable_thinking":false}`, "-t", "6"}},
	"own flags":  {"model": "c.gguf", "ctx": 4096, "kv_quant": "f16", "extra_args": []any{"--ctx-checkpoints-device", "0", "--cache-ram", "64", "--ctx-checkpoints", "3", "-ncmoe", "21"}},
	"a spare":    {"model": "d.gguf", "ctx": 4096, "extra_args": []any{"--checkpoint-near-min-step", "9"}},
}

var launchSettings = []map[string]any{
	{},
	{"worker_model_dir": true, "host_no_mmap": true, "node_host_cache_ram_mib": 5, "ctx_checkpoints": 7, "checkpoint_near_min_step": 11, "ctx_checkpoints_device": 3, "cache_ram_mib": 99},
	{"checkpoint_near_min_step": 0, "ctx_checkpoints_device": 0},
}

// goLaunch renders what Go launches: the scheduler's own host spec
// (scheduler.HostSpecFor, pool.HostLaunchRequest) through the real agent
// launch manager gives, placeholders filled, the same command line and the
// same environment variable.
func TestGoLaunchIsTheAgents(t *testing.T) {
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	node := agentrender.Node{ID: "node-1", Bind: "192.0.2.50", CUDA: true, Device: agentproto.Device{Name: "CUDA0"}}
	n := 0
	for name, p := range launchProfiles {
		for i, over := range launchSettings {
			settings := goSettings(over)
			cfg := &config.Config{Defaults: config.DefaultDefaults(), Logs: config.DefaultLogs()}
			d := &cfg.Defaults
			ints := func(k string) int { v, _ := num(canonNumber(settings[k])); return int(v) }
			d.WorkerModelDir, d.HostNoMmap = settings["worker_model_dir"].(bool), settings["host_no_mmap"].(bool)
			d.NodeHostCacheRAMMiB, d.CtxCheckpoints, d.CacheRAMMiB = ints("node_host_cache_ram_mib"), ints("ctx_checkpoints"), ints("cache_ram_mib")
			d.CheckpointNearMinStep, d.CtxCheckpointsDevice = ints("checkpoint_near_min_step"), ints("ctx_checkpoints_device")

			ctx, _ := num(canonNumber(p["ctx"]))
			args, env, err := goLaunch(p, ctx, canonNumbers(settings))
			if err != nil {
				t.Fatal(err)
			}
			cp := core.Profile{Name: "p", Kind: core.KindLlama, Model: str(p["model"]), Ctx: int(ctx), KVQuant: str(p["kv_quant"])}
			cp.FlashAttn, _ = p["flash_attn"].(bool)
			if v, ok := p["parallel"].(int); ok {
				cp.Parallel = v
			}
			for _, a := range list(p["extra_args"]) {
				cp.ExtraArgs = append(cp.ExtraArgs, str(a))
			}
			pl := core.Placement{Host: "node-1", Nodes: []core.PlacedNode{{ID: "node-1", Addr: "192.0.2.50:50052", BudgetMiB: 9000}}}
			spec := scheduler.HostSpecFor(cfg, cp, pl, scheduler.HostSpecFacts{CanHostDeviceLast: func(core.NodeID) bool { return true }})
			spec.APIKey = "a-key-of-at-least-sixteen"
			if err := root.ModelFile(node.ID, cp.Model); err != nil {
				t.Fatal(err)
			}
			got, refused := root.Launch(node, pool.HostLaunchRequest("ln-1", "", spec))
			if refused != "" {
				t.Fatalf("%s, settings %d: %s", name, i, refused)
			}
			// the agent's values back to the placeholders they fill
			real := slices.Clone(got.Args)
			for j := 0; j+1 < len(real); j++ {
				switch real[j] {
				case "--host":
					real[j+1] = "{bind}"
				case "--port":
					real[j+1] = "{port}"
				case "--api-key-file":
					real[j+1] = "{keyfile}"
				case "-m":
					if !strings.HasSuffix(strings.ReplaceAll(real[j+1], `\`, "/"), "/"+cp.Model) {
						t.Fatalf("model path %s", real[j+1])
					}
					real[j+1] = "{file:" + cp.Model + "}"
				}
			}
			if !slices.Equal(args, real) || got.Program != "llama-server" {
				t.Errorf("%s, settings %d:\nthe tool  %q\nthe agent %q (%s)", name, i, args, real, got.Program)
			}
			for k, v := range env {
				if !slices.Contains(got.Env, k+"="+v) {
					t.Errorf("%s, settings %d: the agent's environment %q lacks %s=%s", name, i, got.Env, k, v)
				}
			}
			n++
		}
	}
	if n != len(launchProfiles)*len(launchSettings) {
		t.Fatalf("%d cases", n)
	}
}

// A twin made by make launches, by its own script's plan, what goLaunch
// renders, for every profile and settings case.
func TestMadeTwinPlansGoLaunch(t *testing.T) {
	for name, extra := range launchProfiles {
		for i, over := range launchSettings {
			f, url := fleet(t)
			f.render, f.settings = true, goSettings(over)
			p := llamaProfile()
			for _, k := range []string{"kv_quant", "flash_attn", "extra_args"} {
				delete(p, k)
			}
			for k, v := range extra {
				p[k] = v
			}
			f.profiles["alpha"], f.plans["alpha"]["ctx"] = p, p["ctx"]
			if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
				t.Fatalf("%s, settings %d: %s", name, i, errs)
			}
			po, err := comparedPlans(t.Context(), &Client{Base: url}, []string{"alpha"}, true, nil)
			if err != nil || !po.Equal {
				t.Errorf("%s, settings %d: %v %+v", name, i, err, po)
			}
		}
	}
}

// A twin on more than one node is not compared without a load, so a model
// test never covers it.
func TestLaunchOfASplitIsNotCompared(t *testing.T) {
	p := map[string]any{"model": "a.gguf", "force_nodes": []any{"node-1", "node-2"}}
	tp := map[string]any{"script": map[string]any{"roles": []any{map[string]any{}, map[string]any{}}}}
	if d := launchDiffs(p, map[string]any{}, tp, canonNumbers(goSettings(nil))); len(d) != 1 || !strings.Contains(d[0].Field, "one-node twin only") {
		t.Fatalf("%+v", d)
	}
}

// A setting the rendering needs that is missing or of another type is a
// difference, never a default; and a secret is not printed.
func TestLaunchDiffsSaysWhatItCannotCompare(t *testing.T) {
	f, _ := fleet(t)
	p, tp := f.profiles["alpha"], f.plans["alpha--script"]
	for _, k := range []string{"host_no_mmap", "node_host_cache_ram_mib", "ctx_checkpoints", "checkpoint_near_min_step", "ctx_checkpoints_device", "worker_model_dir"} {
		s := canonNumbers(goSettings(nil))
		delete(s, k)
		if d := launchDiffs(p, goPlan(), tp, s); len(d) != 1 || !strings.Contains(fmt.Sprint(d), k) {
			t.Errorf("without %s: %+v", k, d)
		}
	}
	p["extra_args"] = []any{"--hf-token", "hunter2-one"}
	obj(list(obj(tp["script"])["roles"])[0])["args"] = []any{"--hf-token", "hunter2-two"}
	if d := fmt.Sprint(launchDiffs(p, goPlan(), tp, canonNumbers(goSettings(nil)))); strings.Contains(d, "hunter2") {
		t.Errorf("a secret is printed: %s", d)
	}
}

// A model file's route takes a .gguf path only.
func TestModelFileRoute(t *testing.T) {
	for path, want := range map[string]bool{"/api/models/a.gguf": true, "/api/models/sub/a-00001-of-00002.gguf": true, "/api/models/trash": false, "/api/models/": false,
		"/api/models/../config/x.gguf": false, "/api/models/a.gguf/icon": false, "/api/models/a%20b.gguf": true, "/api/models//a.gguf": false} {
		if got := allowed("GET", path); got != want {
			t.Errorf("GET %s allowed %v, want %v", path, got, want)
		}
	}
	if allowed("POST", "/api/models/a.gguf") || allowed("DELETE", "/api/models/a.gguf") {
		t.Error("a write to a model file is allowed")
	}
}

// The unload's event may come a moment after the unload: the test waits.
func TestModelTestWaitsForTheHistory(t *testing.T) {
	f, url := family(t)
	calls := 0
	c := &Client{Base: url}
	f.mu.Lock()
	f.insts["alpha--script"] = f.instance("alpha--script", twinCmd)
	f.event("loadFinished", "alpha--script", 1, map[string]any{"outcome": "ready"})
	f.mu.Unlock()
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.event("instanceUnloaded", "alpha--script", 2, map[string]any{"reason": "api", "ended_normally": true})
	}()
	at, _ := time.Parse(time.RFC3339, "2026-12-28T08:00:00Z")
	why, _, err := loadFaults(t.Context(), c, "alpha--script", at, []string{"node-1"}, 10*time.Millisecond, func(historyEvent) *Learned { return nil })
	f.mu.Lock()
	for _, x := range f.calls {
		if strings.HasPrefix(x, "GET /api/history") {
			calls++
		}
	}
	f.mu.Unlock()
	if err != nil || len(why) != 0 || calls < 2 {
		t.Fatalf("%v %v after %d reads", why, err, calls)
	}
}

func canonNumber(v any) any { return canonNumbers(map[string]any{"v": v})["v"] }

// canonNumbers is m as the client decodes it from the API.
func canonNumbers(m map[string]any) map[string]any { return obj(canon(m)) }
