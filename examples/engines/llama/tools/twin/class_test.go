package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The proof class: profiles of one model on the same machines, run by the
// same script on the same build, share one load proof (class.go).

// madePair is alpha and its twin as make wrote them, from the fake's export.
func madePair(t *testing.T) (p, twin map[string]any) {
	t.Helper()
	_, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	ex, err := (&Client{Base: url}).Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ex.Profiles["alpha"], ex.Profiles["alpha--script"]
}

// edited is a deep copy of p and twin with edit applied to the copy
// (opts is the twin's options).
func edited(p, twin map[string]any, edit func(p, twin, opts map[string]any)) (map[string]any, map[string]any) {
	p2, t2 := canon(p).(map[string]any), canon(twin).(map[string]any)
	edit(p2, t2, obj(t2["options"]))
	return p2, t2
}

// setArgs replaces the twin's extra_arg_N options (and P's extra_args).
func setArgs(p, opts map[string]any, args ...string) {
	for k := range maps.Clone(opts) {
		if strings.HasPrefix(k, "extra_arg_") {
			delete(opts, k)
		}
	}
	var l []any
	for i, a := range args {
		opts[fmt.Sprintf("extra_arg_%d", i+1)] = a
		l = append(l, a)
	}
	p["extra_args"] = l
}

// TestClassSharesOnlyWhatMayDiffer: a class member may differ from another
// in ctx, the figures copied from its own Go plan, the name fields, thinking
// on or off and the listed sampling-free flags. Any other difference, in one
// member, is another class.
func TestClassSharesOnlyWhatMayDiffer(t *testing.T) {
	p, twin := madePair(t)
	base, err := classOf(p, twin)
	if err != nil {
		t.Fatal(err)
	}
	if base.Model != "example.gguf" || base.Build != "b1" || base.Shape != "single" || fmt.Sprint(base.Nodes) != "[node-1]" || len(base.Key) != 64 {
		t.Fatalf("class %+v", base)
	}
	thinkingArgs := []string{"--chat-template-kwargs", `{"enable_thinking": false}`, "-t", "6", "--ctx-checkpoints-device", "0"}
	same := []struct {
		name string
		edit func(p, twin, opts map[string]any)
	}{
		{"another ctx", func(p, _, o map[string]any) { p["ctx"], o["ctx"] = 131072, 131072 }},
		{"other figures", func(_, _, o map[string]any) {
			o["device_mib"], o["buffers_mib"], o["buffers_device_mib"], o["ckpt_cell_mib"] = 7000, 6000, 5900, 12
		}},
		{"the name fields", func(p, tw, _ map[string]any) {
			p["description"], p["aliases"], p["stage"], tw["description"], tw["stage"] = "x", []any{"y"}, "test", "z", "production"
		}},
		{"needs_mib", func(p, _, _ map[string]any) { p["needs_mib"] = 9999 }},
		{"thinking on", func(p, _, o map[string]any) {
			setArgs(p, o, "--chat-template-kwargs", `{"enable_thinking":true}`, "-t", "6", "--ctx-checkpoints-device", "0")
		}},
		{"thinking by reasoning budget", func(p, _, o map[string]any) {
			setArgs(p, o, append(thinkingArgs, "--reasoning-budget", "0")...)
		}},
		{"--reasoning-budget= form", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "--reasoning-budget=-1")...) }},
		{"the thinking flag dropped", func(p, _, o map[string]any) { setArgs(p, o, thinkingArgs[2:]...) }},
		{"the thinking flag moved", func(p, _, o map[string]any) {
			setArgs(p, o, "-t", "6", "--ctx-checkpoints-device", "0", "--chat-template-kwargs", `{"enable_thinking": true}`)
		}},
	}
	for _, c := range same {
		t.Run("shares/"+c.name, func(t *testing.T) {
			got, err := classOf(edited(p, twin, c.edit))
			if err != nil || got.Key != base.Key {
				t.Fatalf("%v: key %s, want %s (%+v)", err, short(got.Key), short(base.Key), got)
			}
		})
	}
	differs := []struct {
		name string
		edit func(p, twin, opts map[string]any)
	}{
		{"another model", func(p, _, o map[string]any) { p["model"], o["model"] = "other.gguf", "other.gguf" }},
		{"the twin's model only", func(_, _, o map[string]any) { o["model"] = "other.gguf" }},
		{"P's model only", func(p, _, _ map[string]any) { p["model"] = "other.gguf" }},
		{"another pinned build", func(_, tw, _ map[string]any) { tw["engines"] = map[string]any{"llama": "b2"} }},
		{"another figures build", func(_, _, o map[string]any) { o["figures_build"] = "b2" }},
		{"other build digests", func(_, _, o map[string]any) { o["figures_digests"] = "linux-x86_64-cuda=files:dXc" }},
		{"another node", func(p, _, o map[string]any) { p["force_nodes"], o["node"] = []any{"node-2"}, "node-2" }},
		{"the twin's node only", func(_, _, o map[string]any) { o["node"] = "node-2" }},
		{"P's node only", func(p, _, _ map[string]any) { p["force_nodes"] = []any{"node-2"} }},
		{"another host word", func(p, _, _ map[string]any) { p["host"] = "server" }},
		{"a tensor_split", func(p, _, _ map[string]any) { p["tensor_split"] = []any{1} }},
		{"another kv_quant", func(_, _, o map[string]any) { o["kv_quant"] = "q8_0" }},
		{"flash_attn off", func(_, _, o map[string]any) { o["flash_attn"] = false }},
		{"parallel set", func(_, _, o map[string]any) { o["parallel"] = 2 }},
		{"another thread count", func(p, _, o map[string]any) {
			setArgs(p, o, "--chat-template-kwargs", `{"enable_thinking": false}`, "-t", "8", "--ctx-checkpoints-device", "0")
		}},
		{"an extra flag", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "--no-mmap")...) }},
		{"the flags in another order", func(p, _, o map[string]any) {
			setArgs(p, o, "-t", "6", "--no-op-offload", "--chat-template-kwargs", `{"enable_thinking": false}`)
		}},
		{"template kwargs beyond thinking", func(p, _, o map[string]any) {
			setArgs(p, o, "--chat-template-kwargs", `{"enable_thinking": false, "x": 1}`, "-t", "6", "--ctx-checkpoints-device", "0")
		}},
		{"a reasoning budget that is a size", func(p, _, o map[string]any) {
			setArgs(p, o, append(thinkingArgs, "--reasoning-budget", "512")...)
		}},
		// strict (29 Dec): what is placed where is the class's
		{"-ncmoe added", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "-ncmoe", "21")...) }},
		{"--n-cpu-moe= form", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "--n-cpu-moe=21")...) }},
		{"checkpoints device dropped", func(p, _, o map[string]any) { setArgs(p, o, thinkingArgs[:4]...) }},
		{"checkpoints device on another device", func(p, _, o map[string]any) {
			setArgs(p, o, "--chat-template-kwargs", `{"enable_thinking": false}`, "-t", "6", "--ctx-checkpoints-device", "1")
		}},
		{"a reasoning budget without its value", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "--reasoning-budget")...) }},
		{"-ncmoe without a number", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "-ncmoe", "all")...) }},
		{"-ncmoe last without its value", func(p, _, o map[string]any) { setArgs(p, o, append(thinkingArgs, "-ncmoe")...) }},
		{"another script", func(_, tw, _ map[string]any) { tw["script"] = str(tw["script"]) + "\n# edited\n" }},
		{"another ready timeout", func(_, _, o map[string]any) { o["ready_timeout_s"] = 900 }},
		{"a ttl", func(_, tw, _ map[string]any) { tw["ttl"] = "1h" }},
		{"a checkpoint family", func(_, _, o map[string]any) { o["ckpt_family"] = "swa" }},
		{"an option the class does not know", func(_, _, o map[string]any) { o["n_layer"] = 64 }},
		{"another kind", func(_, tw, _ map[string]any) { tw["kind"] = "llama" }},
		// review M1: P's own body is the class's too, so a P edited after
		// make never keeps its twin in the carrier's class
		{"P's extra arg only", func(p, _, _ map[string]any) { p["extra_args"] = append(list(p["extra_args"]), "--no-mmap") }},
		{"P's kv_quant only", func(p, _, _ map[string]any) { p["kv_quant"] = "q8_0" }},
		{"P's parallel only", func(p, _, _ map[string]any) { p["parallel"] = 2 }},
		{"P's flash_attn only", func(p, _, _ map[string]any) { p["flash_attn"] = false }},
		{"P's load_timeout only", func(p, _, _ map[string]any) { p["load_timeout"] = "45m" }},
		{"P's ttl only", func(p, _, _ map[string]any) { p["ttl"] = "1h" }},
		{"P's stall_timeout only", func(p, _, _ map[string]any) { p["stall_timeout"] = "5m" }},
		{"P's thinking only", func(p, _, _ map[string]any) {
			p["extra_args"] = []any{"--chat-template-kwargs", `{"enable_thinking": false, "x": 1}`, "-t", "6", "--ctx-checkpoints-device", "0"}
		}},
		{"P's ctx-checkpoints device only", func(p, _, _ map[string]any) {
			p["extra_args"] = []any{"--chat-template-kwargs", `{"enable_thinking": false}`, "-t", "6", "--ctx-checkpoints-device", "1"}
		}},
	}
	for _, c := range differs {
		t.Run("differs/"+c.name, func(t *testing.T) {
			got, err := classOf(edited(p, twin, c.edit))
			if err == nil && got.Key == base.Key {
				t.Fatalf("shares the class %s", short(base.Key))
			}
		})
	}
}

// TestSplitClassNeedsTheSameShape: a split's weights and node order are
// the class's shape.
func TestSplitClassNeedsTheSameShape(t *testing.T) {
	f, url := splitFleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1", "--n-layer", "beta=64", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	p, twin := f.profiles["beta"], f.profiles["beta--script"]
	base, err := classOf(p, twin)
	if err != nil || base.Shape != "split 33:33:34" || fmt.Sprint(base.Nodes) != "[node-1 node-2 node-3]" {
		t.Fatalf("%v %+v", err, base)
	}
	for name, edit := range map[string]func(p, twin, opts map[string]any){
		"other weights": func(p, _, o map[string]any) { p["tensor_split"], o["weight_3"] = []any{33, 33, 35}, 35 },
		"another order": func(p, _, o map[string]any) {
			p["force_nodes"], o["node_2"], o["node_3"] = []any{"node-1", "node-3", "node-2"}, "node-3", "node-2"
		},
		"a node swapped": func(p, _, o map[string]any) {
			p["force_nodes"], o["node_3"] = []any{"node-1", "node-2", "node-4"}, "node-4"
		},
	} {
		if got, err := classOf(edited(p, twin, edit)); err == nil && got.Key == base.Key {
			t.Errorf("%s: shares the class", name)
		}
	}
	if got, err := classOf(edited(p, twin, func(_, _, o map[string]any) { o["device_mib_2"] = 7100 })); err != nil || got.Key != base.Key {
		t.Errorf("another need on a node (a figure): %v %+v", err, got)
	}
}

// ---- record and swap with a class proof ----

// member is alpha's class mate: another ctx and thinking on, nothing else.
// Its plans give another need.
const member = "alpha:128k"

func memberProfile() map[string]any {
	p := llamaProfile()
	p["ctx"], p["needs_mib"] = 131072, 7100
	p["extra_args"] = []any{"--chat-template-kwargs", `{"enable_thinking": true}`, "-t", "6", "--ctx-checkpoints-device", "0"}
	delete(p, "aliases")
	return p
}

func memberPlans(f *fakeAPI, name string, twinNeed int) {
	gp := goPlan()
	gp["ctx"] = 131072
	obj(list(obj(gp["memory"])["nodes"])[0])["will_take_mib"] = 7600
	f.plans[name] = gp
	tp := twinPlan("b1")
	tp["memory"] = gp["memory"]
	obj(list(obj(tp["script"])["roles"])[0])["device_mib"] = twinNeed
	f.plans[name+TwinSuffix] = tp
}

// classFleet is fleet with alpha proven and its class mate made: the record
// file holds alpha's passing line.
func classFleet(t *testing.T) (*fakeAPI, string, string) {
	f, url := fleet(t)
	f.profiles[member] = memberProfile()
	memberPlans(f, member, 7600)
	rec := proven(t, f, url, operatorPass...)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", member, "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	return f, url, rec
}

// recordPlanOnly records name from its plan comparison alone.
func recordPlanOnly(t *testing.T, url, rec, name string) (int, Record, string) {
	t.Helper()
	dir := t.TempDir()
	_, out, _ := tool(t, "plan", "--api", url, "--profiles", name)
	plan := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(plan, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := tool(t, "record", "--api", url, "--file", rec, "--profile", name, "--plan", plan)
	var r Record
	if code == 0 {
		r = decode[Record](t, out)
	}
	return code, r, errs
}

func TestMemberSwapsOnTheCarriersProof(t *testing.T) {
	f, url, rec := classFleet(t)
	code, r, errs := recordPlanOnly(t, url, rec, member)
	if code != 0 || !r.Pass || r.LoadProof != "class" || r.Carrier != "alpha" || r.Class == nil || r.Proofs["plan"].Status != "pass" {
		t.Fatalf("exit %d: %s\n%+v", code, errs, r)
	}
	if !strings.Contains(errs, "class "+short(r.Class.Key)) || !strings.Contains(errs, "carried by alpha") {
		t.Errorf("record does not say which proof it relied on: %s", errs)
	}
	recs, _ := latestRecords(rec)
	if a := recs["alpha"]; a.LoadProof != "own" || a.Class == nil || a.Class.Key != r.Class.Key {
		t.Fatalf("the carrier's line %+v", a)
	}

	code, out, errs := tool(t, "swap", "--api", url, "--profiles", "alpha,"+member, "--record", rec, "--apply")
	if code != 0 || f.profiles[member+LlamaSuffix] == nil {
		t.Fatalf("swap: exit %d: %s", code, errs)
	}
	so := decode[SwapOut](t, out)
	if so.Profiles[0].LoadProof != "own" || !strings.HasPrefix(so.Profiles[1].LoadProof, "class "+short(r.Class.Key)+", carried by alpha") {
		t.Fatalf("swap's load proofs: %q, %q", so.Profiles[0].LoadProof, so.Profiles[1].LoadProof)
	}
}

func TestClassProofRefusals(t *testing.T) {
	t.Run("a member that differs in one thing does not share", func(t *testing.T) {
		f, url, rec := classFleet(t)
		obj(f.profiles[member+TwinSuffix]["options"])["kv_quant"] = "q8_0"
		f.profiles[member]["kv_quant"] = "q8_0"
		code, r, errs := recordPlanOnly(t, url, rec, member)
		if code != 0 || r.Pass || r.LoadProof != "" || !strings.Contains(errs, "no passing load proof") {
			t.Fatalf("exit %d: %s\n%+v", code, errs, r)
		}
		code, _, errs = tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
		if code != 1 || f.profiles[member+LlamaSuffix] != nil {
			t.Fatalf("swap: exit %d: %s", code, errs)
		}
	})
	t.Run("a member not at parity is refused", func(t *testing.T) {
		f, url, rec := classFleet(t)
		memberPlans(f, member, 7000) // the twin plans another need than Go
		code, r, errs := recordPlanOnly(t, url, rec, member)
		if code != 0 || r.Pass || r.Proofs["plan"].Status != "fail" {
			t.Fatalf("exit %d: %s\n%+v", code, errs, r)
		}
		code, _, errs = tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "plan fail") {
			t.Fatalf("swap: exit %d: %s", code, errs)
		}
	})
	t.Run("a member on a new build has no class proof", func(t *testing.T) {
		f, url, rec := classFleet(t)
		tw := f.profiles[member+TwinSuffix]
		tw["engines"] = map[string]any{"llama": "b2"}
		obj(tw["options"])["figures_build"], obj(tw["options"])["figures_digests"] = "b2", figuresDigests(f.llama["b2"])
		f.plans[member+TwinSuffix] = twinPlan("b2")
		f.plans[member+TwinSuffix]["memory"] = f.plans[member]["memory"]
		obj(list(obj(f.plans[member+TwinSuffix]["script"])["roles"])[0])["device_mib"] = 7600
		code, r, errs := recordPlanOnly(t, url, rec, member)
		if code != 0 || r.Pass || r.LoadProof != "" {
			t.Fatalf("exit %d: %s\n%+v", code, errs, r)
		}
	})
	t.Run("the build's programs changed after the class proof", func(t *testing.T) {
		f, url, rec := classFleet(t)
		if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass {
			t.Fatalf("exit %d: %s", code, errs)
		}
		f.llama["b1"] = map[string]string{"linux-x86_64-cuda": "d1c-new", "linux-x86_64-vulkan": "d1v"}
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "expired") || f.profiles[member+LlamaSuffix] != nil {
			t.Fatalf("swap: exit %d: %s", code, errs)
		}
	})
	t.Run("the carrier's newest line no longer passes", func(t *testing.T) {
		f, url, rec := classFleet(t)
		if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass {
			t.Fatalf("exit %d: %s", code, errs)
		}
		// alpha again, plan only: no load proofs, and its own older line
		// does not carry it
		if code, r, errs := recordPlanOnly(t, url, rec, "alpha"); code != 0 || r.Pass || r.LoadProof != "" {
			t.Fatalf("exit %d: %s\n%+v", code, errs, r)
		}
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "expired") || f.profiles[member+LlamaSuffix] != nil {
			t.Fatalf("swap: exit %d: %s", code, errs)
		}
	})
	t.Run("a member does not carry", func(t *testing.T) {
		f, url, rec := classFleet(t)
		if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass {
			t.Fatalf("exit %d: %s", code, errs)
		}
		third := "alpha:96k"
		f.profiles[third] = memberProfile()
		f.profiles[third]["ctx"] = 98304
		memberPlans(f, third, 7600)
		f.plans[third]["ctx"] = 98304
		if code, _, errs := tool(t, "make", "--api", url, "--profiles", third, "--build", "b1", "--apply"); code != 0 {
			t.Fatal(errs)
		}
		if code, _, errs := recordPlanOnly(t, url, rec, "alpha"); code != 0 { // the carrier's proof gone
			t.Fatal(errs)
		}
		code, r, errs := recordPlanOnly(t, url, rec, third)
		if code != 0 || r.Pass || r.LoadProof != "" {
			t.Fatalf("carried by a member: exit %d: %s\n%+v", code, errs, r)
		}
	})
	t.Run("a member's own failed load proof is not replaced", func(t *testing.T) {
		_, url, rec := classFleet(t)
		dir := t.TempDir()
		_, out, _ := tool(t, "plan", "--api", url, "--profiles", member)
		plan := filepath.Join(dir, "plan.json")
		_ = os.WriteFile(plan, []byte(out), 0o644)
		code, out, errs := tool(t, "record", "--api", url, "--file", rec, "--profile", member, "--plan", plan,
			"--peaks-a", "5937,5940,5935", "--peaks-b", "7950,7948,7951", "--need", "7600")
		r := decode[Record](t, out)
		if code != 0 || r.Pass || r.LoadProof != "" || r.Proofs["memory"].Status != "fail" {
			t.Fatalf("exit %d: %s\n%+v", code, errs, r)
		}
	})
}

// TestPlanShowsTheClasses: twin plan groups the profiles it compares by
// class before anything is swapped.
func TestPlanShowsTheClasses(t *testing.T) {
	f, url, _ := classFleet(t)
	f.profiles["other"] = map[string]any{"model": "other.gguf", "ctx": 8192, "force_nodes": []any{"node-1"}, "host": "node", "load_timeout": "2m"}
	f.plans["other"] = goPlan()
	f.plans["other"]["ctx"] = 8192
	f.plans["other--script"] = twinPlan("b1")
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "other", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	_, out, errs := tool(t, "plan", "--api", url, "--profiles", "alpha,"+member+",other")
	po := decode[PlanOut](t, out)
	if len(po.Classes) != 2 || fmt.Sprint(po.Classes[0].Members) != "[alpha "+member+"]" || fmt.Sprint(po.Classes[1].Members) != "[other]" ||
		po.Classes[0].Model != "example.gguf" || po.Profiles[1].Class == nil || po.Profiles[1].Class.Key != po.Classes[0].Key {
		t.Fatalf("classes %+v\n%s", po.Classes, errs)
	}
	if !strings.Contains(errs, "2 proof classes") {
		t.Errorf("stderr does not count the classes: %s", errs)
	}
}

// TestRecordKeepsTheMappedModelFiles: the model is the class's by its name;
// the line keeps the files the node captures saw mapped as evidence.
func TestRecordKeepsTheMappedModelFiles(t *testing.T) {
	_, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	host := capRole("host", "node-1", "llama-server")
	host.Files = []CaptureFile{{Path: "/models/example.gguf", Size: 15733756512}}
	r, _ := compareAndRecord(t, url, nodeCapture("alpha", host), nodeCapture("alpha--script", host))
	if fmt.Sprint(r.ModelFiles) != "[{node-1 /models/example.gguf 15733756512}]" {
		t.Fatalf("model files %+v", r.ModelFiles)
	}
}

// A class member passes on its carrier's proof only while its twin is
// exactly what make makes from its P now (review M1, the stricter fix, and
// S1): a ctx or thinking flag edited on one side only, or a copied figure
// that is not the Go plan's now, is refused at record and at swap.
func TestClassMemberIsWhatMakeMakesNow(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI)
	}{
		{"the twin's ctx only", func(f *fakeAPI) { obj(f.profiles[member+TwinSuffix]["options"])["ctx"] = 65536 }},
		{"P's ctx only", func(f *fakeAPI) { f.profiles[member]["ctx"] = 65536 }},
		{"the twin's thinking only", func(f *fakeAPI) {
			obj(f.profiles[member+TwinSuffix]["options"])["extra_arg_2"] = `{"enable_thinking": false}`
		}},
		{"a stale buffers_mib", func(f *fakeAPI) { obj(f.profiles[member+TwinSuffix]["options"])["buffers_mib"] = 1 }},
		{"a stale ckpt_cell_mib", func(f *fakeAPI) { obj(f.profiles[member+TwinSuffix]["options"])["ckpt_cell_mib"] = 99 }},
	} {
		t.Run("record/"+c.name, func(t *testing.T) {
			f, url, rec := classFleet(t)
			c.edit(f)
			code, _, errs := recordPlanOnly(t, url, rec, member)
			if code != 1 || !strings.Contains(errs, "cannot pass on a class proof") {
				t.Fatalf("exit %d: %s", code, errs)
			}
		})
	}
	t.Run("swap/Go's buffers moved after the record", func(t *testing.T) {
		f, url, rec := classFleet(t)
		if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass || r.LoadProof != "class" {
			t.Fatalf("exit %d: %s", code, errs)
		}
		row := obj(list(obj(f.plans[member]["memory"])["nodes"])[0])
		row["projected_model_mib"], row["projected_context_mib"], row["projected_compute_mib"] = 5000, 1200, 400
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "cannot pass on a class proof") || f.profiles[member+LlamaSuffix] != nil {
			t.Fatalf("swap: exit %d: %s", code, errs)
		}
	})
}

// review S4: a key of another format version is another class.
func TestClassKeyVersioned(t *testing.T) {
	p, twin := madePair(t)
	a, _ := classOf(p, twin)
	old := classKeyVersion
	classKeyVersion = old - 1
	defer func() { classKeyVersion = old }()
	if b, _ := classOf(p, twin); a.Key == b.Key {
		t.Fatal("the key does not change with its version")
	}
}

// review M2: a class proof is refused when the class records no programs
// digests or no build, or its build is not in the engine store: the
// expiry check on the build's programs cannot run then.
func TestClassProofNeedsTheBuildsDigests(t *testing.T) {
	eng := Engines{Builds: map[string]map[string]string{"b1": {"linux-x86_64-cuda": "d1c"}}}
	for _, c := range []struct {
		name  string
		class ProofClass
		says  string
	}{
		{"no digests", ProofClass{Build: "b1"}, "records no programs digests"},
		{"no build", ProofClass{FiguresDigests: "linux-x86_64-cuda=files:d1c"}, "pins no build"},
		{"a build not in the store", ProofClass{Build: "b9", FiguresDigests: "linux-x86_64-cuda=files:d9c"}, "is not in the engine store"},
	} {
		if err := classUsable(c.class, eng); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", c.name, err, c.says)
		}
	}
	if err := classUsable(ProofClass{Build: "b1", FiguresDigests: "linux-x86_64-cuda=files:d1c"}, eng); err != nil {
		t.Errorf("a class with its build's digests: %v", err)
	}

	t.Run("record: twins made without digests", func(t *testing.T) {
		f, url, rec := classFleet(t)
		for _, n := range []string{"alpha", member} {
			delete(obj(f.profiles[n+TwinSuffix]["options"]), "figures_digests")
		}
		recarry(t, f, url, rec)
		code, _, errs := recordPlanOnly(t, url, rec, member)
		if code != 1 || !strings.Contains(errs, "records no programs digests") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("swap: the build gone from the store", func(t *testing.T) {
		f, url, rec := classFleet(t)
		if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass {
			t.Fatalf("exit %d: %s", code, errs)
		}
		delete(f.llama, "b1")
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "is not in the engine store") || f.profiles[member+LlamaSuffix] != nil {
			t.Fatalf("swap: exit %d: %s", code, errs)
		}
	})
}

// recarry rewrites alpha's line in rec as a carrier of alpha's bodies as
// they are in f now (a carrier made on those bodies).
func recarry(t *testing.T, f *fakeAPI, url, rec string) {
	t.Helper()
	recs, err := latestRecords(rec)
	if err != nil {
		t.Fatal(err)
	}
	a := recs["alpha"]
	ex, err := (&Client{Base: url}).Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cl, err := classOf(ex.Profiles["alpha"], ex.Profiles["alpha"+TwinSuffix])
	if err != nil {
		t.Fatal(err)
	}
	a.Class, a.ProfileSHA256, a.TwinSHA256 = &cl, bodyHash(ex.Profiles["alpha"]), bodyHash(ex.Profiles["alpha"+TwinSuffix])
	b, _ := json.Marshal(a)
	if err := os.WriteFile(rec, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// review S3: a carrier carries only while its bodies are the ones its
// line was recorded on: a carrier edited after its proof carries nothing,
// at record and at swap.
func TestEditedCarrierDoesNotCarry(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI)
	}{
		{"the carrier's P", func(f *fakeAPI) { f.profiles["alpha"]["description"] = "edited after its proof" }},
		{"the carrier's twin", func(f *fakeAPI) { f.profiles["alpha"+TwinSuffix]["ttl"] = "1h" }},
	} {
		t.Run("record/"+c.name, func(t *testing.T) {
			f, url, rec := classFleet(t)
			c.edit(f)
			code, r, errs := recordPlanOnly(t, url, rec, member)
			if code != 0 || r.Pass || r.LoadProof != "" {
				t.Fatalf("exit %d: %s\n%+v", code, errs, r)
			}
		})
		t.Run("swap/"+c.name, func(t *testing.T) {
			f, url, rec := classFleet(t)
			if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass {
				t.Fatalf("exit %d: %s", code, errs)
			}
			c.edit(f)
			code, _, errs := tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
			if code != 1 || !strings.Contains(errs, "changed after its record line") || f.profiles[member+LlamaSuffix] != nil {
				t.Fatalf("swap: exit %d: %s", code, errs)
			}
		})
	}
	t.Run("a carrier swapped as recorded still carries", func(t *testing.T) {
		f, url, rec := classFleet(t)
		if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"); code != 0 {
			t.Fatal(errs)
		}
		if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass || r.LoadProof != "class" {
			t.Fatalf("exit %d: %s\n%+v", code, errs, r)
		}
		_ = f
	})
}

// review N2: the swap refusal for bodies changed after the line names the
// load proofs the line relied on.
func TestSwapRefusalOnChangedBodiesNamesTheLoadProof(t *testing.T) {
	f, url, rec := classFleet(t)
	if code, r, errs := recordPlanOnly(t, url, rec, member); code != 0 || !r.Pass {
		t.Fatalf("exit %d: %s", code, errs)
	}
	f.profiles[member+TwinSuffix]["ttl"] = "1h"
	code, _, errs := tool(t, "swap", "--api", url, "--profiles", member, "--record", rec, "--apply")
	if code != 1 || !strings.Contains(errs, "changed after the record line") || !strings.Contains(errs, "load proofs: class") || !strings.Contains(errs, "carried by alpha") {
		t.Fatalf("swap: exit %d: %s", code, errs)
	}
}
