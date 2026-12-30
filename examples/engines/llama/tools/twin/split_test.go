package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// The split twins: make, plan and swap for a profile with force_nodes and
// tensor_split hosted on its first node (host: node), on three shared-memory nodes.

func splitProfile() map[string]any {
	return map[string]any{"model": "split.gguf", "ctx": 32768, "kv_quant": "q8_0", "flash_attn": true, "host": "node",
		"force_nodes": []any{"node-1", "node-2", "node-3"}, "tensor_split": []any{33, 33, 34}, "load_timeout": "8m",
		"stage": "production", "extra_args": []any{"-t", "6"}}
}

var splitNeeds = []int{8218, 7018, 6089}

// splitGoPlan is goPlan over three nodes: a placement entry and a memory
// row for each, as the scheduler writes them (no role and no share).
func splitGoPlan() map[string]any {
	p := goPlan()
	var pl, rows []any
	for i, n := range []string{"node-1", "node-2", "node-3"} {
		one := goPlan()
		e, row := obj(list(one["placement"])[0]), obj(list(obj(one["memory"])["nodes"])[0])
		e["id"], e["budget_mib"] = n, 11800
		row["id"], row["node"], row["will_take_mib"], row["shared"] = n, n, splitNeeds[i], true
		pl, rows = append(pl, e), append(rows, row)
	}
	p["ctx"], p["placement"] = 32768, pl
	obj(p["memory"])["nodes"] = rows
	return p
}

// splitTwinPlan is the plan report of the twin make writes: script roles
// in order, the serving role share 1, the others 0, which the answer
// leaves out (script.go; PlacedNodeStatus, omitempty).
func splitTwinPlan(needs []int) map[string]any {
	p := twinPlan("b1")
	var pl, roles []any
	for i, n := range []string{"node-1", "node-2", "node-3"} {
		one := twinPlan("b1")
		e, r := obj(list(one["placement"])[0]), obj(list(obj(one["script"])["roles"])[0])
		e["id"], r["node"], r["node_name"], r["device_mib"] = n, n, n, needs[i]
		if i > 0 {
			e["role"] = "helper"
			delete(e, "share")
			r["name"], r["serves"], r["program"] = fmt.Sprintf("w%d", i), false, "rpc-server"
		}
		pl, roles = append(pl, e), append(roles, r)
	}
	p["placement"], obj(p["script"])["roles"] = pl, roles
	return p
}

func splitFleet(t *testing.T) (*fakeAPI, string) {
	f, url := fleet(t)
	f.profiles["beta"] = splitProfile()
	f.plans["beta"] = splitGoPlan()
	f.plans["beta--script"] = splitTwinPlan(splitNeeds)
	return f, url
}

func TestMakeSplitTwin(t *testing.T) {
	f, url := splitFleet(t)
	code, out, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1", "--n-layer", "beta=64", "--apply")
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	tw := f.profiles["beta--script"]
	opts := obj(tw["options"])
	want := map[string]any{"model": "split.gguf", "ctx": 32768.0, "kv_quant": "q8_0", "flash_attn": true, "n_layer": 64.0, "ready_timeout_s": 480.0,
		"node_1": "node-1", "node_2": "node-2", "node_3": "node-3", "weight_1": 33.0, "weight_2": 33.0, "weight_3": 34.0,
		"device_mib_1": 8218.0, "device_mib_2": 7018.0, "device_mib_3": 6089.0, "extra_arg_1": "-t", "extra_arg_2": "6", "figures_build": "b1", "figures_digests": "linux-x86_64-cuda=files:d1c,linux-x86_64-vulkan=files:d1v"}
	got := canon(opts).(map[string]any)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("options\n got %v\nwant %v", got, want)
	}
	src := str(tw["script"])
	if !strings.Contains(src, "over a FIXED, named") || !strings.Contains(src, `"worker_model_dir": True,`) {
		t.Errorf("the twin's script is not split.star with the live CL table")
	}
	// the imported document is a valid configuration
	b, _ := json.Marshal(map[string]any{"profiles": f.profiles})
	doc, err := config.ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }}); err != nil {
		t.Fatalf("the configuration does not build: %v", err)
	}
	// plan: equal, the shares from the twin's weights
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "beta")
	res := decode[PlanOut](t, out)
	if code != 0 || !res.Equal {
		t.Fatalf("plan: exit %d %+v", code, res)
	}
	// a twin whose need on a node is stale: the plan differs
	f.plans["beta--script"] = splitTwinPlan([]int{8218, 7018, 6000})
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "beta")
	res = decode[PlanOut](t, out)
	if code != 1 || len(res.Profiles[0].Differences) != 1 || res.Profiles[0].Differences[0].Field != "need on node-3 (device MiB)" {
		t.Fatalf("plan: exit %d %+v", code, res.Profiles[0].Differences)
	}
	// a twin whose weights differ from Go's shares: the plan differs
	f.plans["beta--script"] = splitTwinPlan(splitNeeds)
	opts["weight_3"] = 35
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "beta")
	if res = decode[PlanOut](t, out); code != 1 || !slices.ContainsFunc(res.Profiles[0].Differences, func(d PlanDiff) bool { return strings.Contains(d.Field, "share (the twin's weight)") }) {
		t.Fatalf("plan: exit %d %+v", code, res.Profiles[0].Differences)
	}
}

func TestMakeSplitRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI)
		args  []string
		says  string
	}{
		{"host chosen at load time", func(f *fakeAPI) { delete(f.profiles["beta"], "host") }, nil, "Go chooses the host among the forced nodes (hostauto.go chooseHostAs)"},
		{"no tensor_split", func(f *fakeAPI) { delete(f.profiles["beta"], "tensor_split") }, nil, "tensor_split has 0 weights for 3 forced nodes"},
		{"weights add up to 0", func(f *fakeAPI) { f.profiles["beta"]["tensor_split"] = []any{0, 0, 0} }, nil, "tensor_split adds up to 0"},
		{"plan in another order", func(f *fakeAPI) {
			pl := list(f.plans["beta"]["placement"])
			pl[1], pl[2] = pl[2], pl[1]
		}, nil, "does not place the profile on its forced nodes in order"},
		{"a node without a need", func(f *fakeAPI) {
			m := obj(f.plans["beta"]["memory"])
			m["nodes"] = list(m["nodes"])[:2]
		}, nil, "no memory row (will_take_mib) for node-3"},
		{"host share at most a half, no n_layer", nil, []string{"--n-layer", ""}, "pass --n-layer beta=<GGUF block_count>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := splitFleet(t)
			if c.setup != nil {
				c.setup(f)
			}
			args := append([]string{"make", "--api", url, "--profiles", "beta", "--build", "b1"}, c.args...)
			if c.args == nil {
				args = append(args, "--n-layer", "beta=64")
			}
			code, out, errs := tool(t, args...)
			if code != 1 || !strings.Contains(out+errs, c.says) {
				t.Fatalf("exit %d, want 1 saying %q:\n%s\n%s", code, c.says, out, errs)
			}
		})
	}
	t.Run("n_layer given", func(t *testing.T) {
		f, url := splitFleet(t)
		if code, _, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1", "--n-layer", "beta=64", "--apply"); code != 0 {
			t.Fatal(errs)
		}
		if n := obj(f.profiles["beta--script"]["options"])["n_layer"]; fmt.Sprint(n) != "64" {
			t.Fatalf("n_layer %v", n)
		}
	})
	t.Run("host above half needs no n_layer", func(t *testing.T) {
		f, url := splitFleet(t)
		f.profiles["beta"]["tensor_split"] = []any{60, 20, 20}
		code, out, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1")
		if code != 0 || !strings.Contains(out, "the host's share is above one half") {
			t.Fatalf("exit %d: %s\n%s", code, errs, out)
		}
	})
}

// The swap of a twin with static needs on a shared-memory node is refused
// unless its script uses the library's learned needs or the operator
// accepts static needs.
func TestSwapStaticNeedsGate(t *testing.T) {
	buffers := func(tw map[string]any) { obj(tw["options"])["buffers_mib"] = "7000" }
	for _, c := range []struct {
		name   string
		shared bool
		script func(string) string
		twin   func(map[string]any)
		args   []string
		ok     bool
		says   string
	}{
		{"dedicated memory", false, nil, nil, nil, true, ""},
		{"shared memory, no buffers_mib", true, nil, nil, nil, false, "static needs (no buffers_mib): after the swap it keeps its copied figures"},
		{"shared memory, no learned_need", true, withoutLearnedNeed, buffers, nil, false, "static needs (the script does not load learned_need)"},
		{"shared memory, accepted", true, nil, nil, []string{"--accept-static-needs", "alpha"}, true, ""},
		{"shared memory, learned needs and buffers", true, nil, buffers, nil, true, ""},
		{"buffers_mib 0", true, nil, func(tw map[string]any) { obj(tw["options"])["buffers_mib"] = "0" }, nil, false, "no buffers_mib"},
		{"a learned_need elsewhere does not count", true, func(s string) string { return withoutLearnedNeed(s) + "\n# learned_need\n" }, buffers, nil, false, "static needs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			rec := proven(t, f, url, operatorPass...)
			if c.shared {
				obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])["shared"] = true
			}
			if c.script != nil || c.twin != nil {
				tw := f.profiles["alpha--script"]
				if c.script != nil {
					tw["script"] = c.script(str(tw["script"]))
				}
				if c.twin != nil {
					c.twin(tw)
				}
				// the record holds the twin's hash: the same proof, on the new body
				recs, err := latestRecords(rec)
				if err != nil {
					t.Fatal(err)
				}
				r := recs["alpha"]
				r.TwinSHA256 = bodyHash(tw)
				if err := appendRecord(rec, &r); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"}, c.args...)
			code, _, errs := tool(t, args...)
			if c.ok != (code == 0) || (!c.ok && !strings.Contains(errs, c.says)) || c.ok != (f.profiles["alpha--llama"] != nil) {
				t.Fatalf("exit %d: %s", code, errs)
			}
		})
	}
	if !usesLearnedNeeds(`load("@llama//llama.star",
    "hosted_roles", "learned_need")`) {
		t.Error("a load over two lines is not seen")
	}
}

// After the swap, twin plan compares P--llama's Go plan with P's: the
// drift check.
func TestPlanDriftAfterSwap(t *testing.T) {
	f, url := fleet(t)
	rec := proven(t, f, url, operatorPass...)
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"); code != 0 {
		t.Fatal(errs)
	}
	f.plans["alpha--llama"], f.plans["alpha"] = goPlan(), twinPlan("b1")
	code, out, _ := tool(t, "plan", "--api", url, "--profiles", "alpha")
	res := decode[PlanOut](t, out)
	if code != 0 || res.Profiles[0].Go != "alpha--llama" || res.Profiles[0].Twin != "alpha" {
		t.Fatalf("exit %d %+v", code, res.Profiles[0])
	}
	// Go learned a higher need: the drift shows
	obj(list(obj(f.plans["alpha--llama"]["memory"])["nodes"])[0])["will_take_mib"] = 7100
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "alpha")
	if res = decode[PlanOut](t, out); code != 1 || res.Profiles[0].Differences[0].Field != "need on node-1 (device MiB)" {
		t.Fatalf("exit %d %+v", code, res.Profiles[0].Differences)
	}
}

// withoutLearnedNeed is a twin script whose library load does not name
// learned_need (the gate parses the script; nothing runs it here).
func withoutLearnedNeed(s string) string {
	out := strings.Replace(s, `"learned_need", `, "", 1)
	if out == s || usesLearnedNeeds(out) {
		panic("withoutLearnedNeed: the twin's load names learned_need otherwise")
	}
	return out
}
