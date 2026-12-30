package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// ---- routes ----

func TestOnlyTheListedRoutes(t *testing.T) {
	f, url := fleet(t)
	c := &Client{Base: url}
	for _, r := range []struct{ m, p string }{{"GET", "/api/config/revisions"}, {"DELETE", "/api/config/profiles/alpha"},
		{"PUT", "/api/config/profiles/alpha"}, {"POST", "/api/models/unload"}, {"GET", "/api/config/export/../profiles"}} {
		err := c.Do(context.Background(), r.m, r.p, nil, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "is not one of the tool's routes") {
			t.Errorf("%s %s: %v, want refused", r.m, r.p, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused route reached the API: %v", f.calls)
	}
	code, out, _ := tool(t, "help")
	for _, r := range Routes {
		if code != 0 || !strings.Contains(out, r.Method) || !strings.Contains(out, r.Path) {
			t.Fatalf("help (exit %d) does not list %s %s:\n%s", code, r.Method, r.Path, out)
		}
	}
}

// ---- make ----

func TestMakeDryRunThenApplyThenUnchanged(t *testing.T) {
	f, url := fleet(t)
	code, out, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1")
	if code != 0 || f.revision != 100 || f.imports != 0 {
		t.Fatalf("dry run: exit %d, revision %d, imports %d: %s", code, f.revision, f.imports, errs)
	}
	if !slices.Contains(f.calls, "POST /api/config/import?dry_run=1&replace=1") {
		t.Fatalf("no dry-run import: %v", f.calls)
	}
	res := decode[MakeOut](t, out)
	if len(res.Profiles) != 1 || res.Profiles[0].Action != "create" {
		t.Fatalf("make: %+v", res.Profiles)
	}
	body := res.Profiles[0].Body
	opts := obj(body["options"])
	want := map[string]any{"model": "example.gguf", "ctx": 65536.0, "kv_quant": "q4_0", "flash_attn": true, "node": "node-1",
		"device_mib": 6841.0, "ready_timeout_s": 435.0, "extra_arg_1": "--chat-template-kwargs", "extra_arg_2": `{"enable_thinking": false}`,
		"extra_arg_3": "-t", "extra_arg_4": "6", "extra_arg_5": "--ctx-checkpoints-device", "extra_arg_6": "0", "figures_build": "b1", "figures_digests": "linux-x86_64-cuda=files:d1c,linux-x86_64-vulkan=files:d1v"}
	if fmt.Sprint(opts) != fmt.Sprint(want) {
		t.Errorf("options\n got %v\nwant %v", opts, want)
	}
	if body["kind"] != "script" || body["stage"] != "test" || obj(body["engines"])["llama"] != "b1" || body["aliases"] != nil {
		t.Errorf("twin body %v", body)
	}
	src := str(body["script"])
	if !strings.Contains(src, "\nCL = {\n    \"cache_ram_mib\": 2048,\n    \"node_host_cache_ram_mib\": 0,\n") || !strings.Contains(src, `"worker_model_dir": True,`) ||
		!strings.Contains(src, `"host_device_first": False,`) || !strings.Contains(src, `"count_host_memory": False,`) ||
		!strings.Contains(src, `"fill_reserve_kib_per_token": 0,`) || !strings.Contains(src, "def plan(req, fleet):") {
		t.Errorf("the script's CL table is not the live settings:\n%s", src[:min(len(src), 3000)])
	}

	code, out, errs = tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply")
	if code != 0 || f.revision != 101 || f.imports != 1 || decode[MakeOut](t, out).NewRevision != 101 {
		t.Fatalf("apply: exit %d, revision %d, imports %d: %s", code, f.revision, f.imports, errs)
	}
	// the imported document is a valid configuration: the twin builds
	b, _ := json.Marshal(map[string]any{"profiles": f.profiles})
	doc, err := config.ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }}); err != nil {
		t.Fatalf("the imported configuration does not build: %v", err)
	}
	if !sameBody(f.profiles["alpha"], llamaProfile()) {
		t.Fatal("make changed the original profile")
	}

	// a re-run changes nothing and imports nothing; the pin is the twin's
	code, out, errs = tool(t, "make", "--api", url, "--profiles", "alpha")
	if code != 0 || f.imports != 1 || f.revision != 101 || decode[MakeOut](t, out).Profiles[0].Action != "unchanged" {
		t.Fatalf("re-run: exit %d, imports %d: %s\n%s", code, f.imports, errs, out)
	}
}

func TestMakeRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fakeAPI)
		args  []string
		says  string
	}{
		{"host server", func(f *fakeAPI) { f.profiles["alpha"]["host"] = "server" }, nil, "host server: llama-server runs on the scheduler's machine"},
		{"host empty", func(f *fakeAPI) { delete(f.profiles["alpha"], "host") }, nil, `host "": single.star hosts on the named node only`},
		{"no force_nodes, no node facts", func(f *fakeAPI) { delete(f.profiles["alpha"], "force_nodes") }, nil, "the platform or the device of node node-1 is not known"},
		{"two nodes, no tensor_split", func(f *fakeAPI) { f.profiles["alpha"]["force_nodes"] = []any{"node-1", "node-2"} }, nil, "tensor_split has 0 weights for 2 forced nodes"},
		{"tensor_split on one node", func(f *fakeAPI) { f.profiles["alpha"]["tensor_split"] = []any{1} }, nil, "tensor_split on a one-node profile"},
		{"max_nodes", func(f *fakeAPI) { f.profiles["alpha"]["max_nodes"] = 2 }, nil, "setting max_nodes cannot be expressed"},
		{"host_device_first", func(f *fakeAPI) { f.profiles["alpha"]["host_device_first"] = true }, nil, "setting host_device_first"},
		{"load_stall_timeout", func(f *fakeAPI) { f.profiles["alpha"]["load_stall_timeout"] = "5m" }, nil, "setting load_stall_timeout"},
		{"no timeout", func(f *fakeAPI) { delete(f.profiles["alpha"], "load_timeout") }, nil, "pass --ready-timeout alpha=<seconds>"},
		{"plan evicts", func(f *fakeAPI) { f.plans["alpha"]["victims"] = []any{map[string]any{"profile": "other"}} }, nil, "evicts 1 instance"},
		{"plan queues", func(f *fakeAPI) { f.plans["alpha"]["action"] = "queue" }, nil, `says "queue"`},
		{"ctx capped", func(f *fakeAPI) { f.plans["alpha"]["ctx"] = 32768 }, nil, "trained-context cap"},
		{"host memory counted", func(f *fakeAPI) { f.plans["alpha"]["host_memory"] = map[string]any{"counted": true} }, nil, "count_host_memory"},
		{"no build", nil, []string{"--build", ""}, "--build is required"},
		{"already swapped", func(f *fakeAPI) { f.profiles["alpha--llama"] = llamaProfile() }, nil, "already swapped"},
		{"other twin there", func(f *fakeAPI) {
			f.profiles["alpha--script"] = map[string]any{"kind": "script", "script": "x", "engines": map[string]any{"llama": "b1"}}
		}, nil, "exists with another body"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			if c.setup != nil {
				c.setup(f)
			}
			args := append([]string{"make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"}, c.args...)
			code, out, errs := tool(t, args...)
			if code != 1 || !strings.Contains(out+errs, c.says) {
				t.Fatalf("exit %d, want 1 saying %q:\n%s\n%s", code, c.says, out, errs)
			}
			if f.imports != 0 || slices.ContainsFunc(f.calls, func(s string) bool { return strings.HasPrefix(s, "POST /api/config/import") }) {
				t.Fatalf("a refused batch imported: %v", f.calls)
			}
		})
	}
	t.Run("revision conflict", func(t *testing.T) {
		f, url := fleet(t)
		f.bumpBeforeImport = true
		code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply")
		if code != 1 || !strings.Contains(errs, "revision conflict") || f.imports != 0 {
			t.Fatalf("exit %d, imports %d: %s", code, f.imports, errs)
		}
	})
	t.Run("more than eight", func(t *testing.T) {
		_, url := fleet(t)
		code, _, errs := tool(t, "make", "--api", url, "--profiles", "a,b,c,d,e,f,g,h,i", "--build", "b1")
		if code != 1 || !strings.Contains(errs, "at most 8") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("one refused stops the batch", func(t *testing.T) {
		f, url := fleet(t)
		f.plans["other"] = goPlan()
		code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha,other", "--build", "b1", "--apply")
		if code != 1 || f.imports != 0 || !strings.Contains(errs, "other refused") {
			t.Fatalf("exit %d, imports %d: %s", code, f.imports, errs)
		}
	})
	t.Run("ready timeout flag", func(t *testing.T) {
		f, url := fleet(t)
		delete(f.profiles["alpha"], "load_timeout")
		code, out, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--ready-timeout", "alpha=500")
		if code != 0 || obj(decode[MakeOut](t, out).Profiles[0].Body["options"])["ready_timeout_s"] != 500.0 {
			t.Fatalf("exit %d: %s\n%s", code, errs, out)
		}
	})
}

// ---- plan ----

func TestPlanCompare(t *testing.T) {
	f, url := fleet(t)
	code, out, errs := tool(t, "plan", "--api", url, "--profiles", "alpha")
	res := decode[PlanOut](t, out)
	if code != 0 || !res.Equal || res.Profiles[0].Compared < 10 {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	// a twin whose plan differs: another node, another need
	tp := twinPlan("b1")
	tp["host_node"] = "node-2"
	obj(list(obj(tp["script"])["roles"])[0])["device_mib"] = 6000
	f.plans["alpha--script"] = tp
	code, out, _ = tool(t, "plan", "--api", url, "--profiles", "alpha")
	res = decode[PlanOut](t, out)
	var fields []string
	for _, d := range res.Profiles[0].Differences {
		fields = append(fields, d.Field)
	}
	if code != 1 || res.Equal || !slices.Contains(fields, "host_node") || !slices.Contains(fields, "need on node-1 (device MiB)") {
		t.Fatalf("exit %d, differences %v", code, fields)
	}
}

// TestPlanCompareNeedsTwoStartingPlans (review M6): plans that would not
// start now, have victims, have no memory rows, or put a twin role on a
// node Go does not use are never equal, even when they match each other.
func TestPlanCompareNeedsTwoStartingPlans(t *testing.T) {
	for _, c := range []struct {
		name  string
		edit  func(gp, tp map[string]any)
		field string
	}{
		{"both queued", func(gp, tp map[string]any) { gp["action"], tp["action"] = "queue", "queue" }, "Go action (must start now)"},
		{"both with a victim", func(gp, tp map[string]any) {
			gp["victims"], tp["victims"] = []any{map[string]any{"profile": "other"}}, []any{map[string]any{"profile": "other"}}
		}, "twin victims (must be none)"},
		{"no memory rows", func(gp, tp map[string]any) { gp["memory"], tp["memory"] = map[string]any{}, map[string]any{} }, "Go memory rows (must be present)"},
		{"an extra twin role on another node", func(gp, tp map[string]any) {
			sc := obj(tp["script"])
			sc["roles"] = append(list(sc["roles"]), map[string]any{"name": "extra", "node": "node-2", "build": "b1", "device_mib": 0, "ram_mib": 0})
		}, "the twin's role nodes (must be Go's nodes)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			gp, tp := goPlan(), twinPlan("b1")
			c.edit(gp, tp)
			pc := comparePlans("alpha", llamaProfile(), gp, tp, nil)
			if pc.Equal || !slices.ContainsFunc(pc.Differences, func(d PlanDiff) bool { return d.Field == c.field }) {
				t.Fatalf("equal %v, differences %+v", pc.Equal, pc.Differences)
			}
		})
	}
	if pc := comparePlans("alpha", llamaProfile(), goPlan(), twinPlan("b1"), nil); !pc.Equal {
		t.Fatalf("the fixtures differ: %+v", pc.Differences)
	}
}

// Go's plan has no role and no share, so the comparison takes them from the
// host_node and the profile: each of them wrong is still a difference.
func TestPlanCompareRoleAndShareWithoutTheGoPlans(t *testing.T) {
	split := map[string]any{"weight_1": 33, "weight_2": 33, "weight_3": 34}
	for _, c := range []struct {
		name  string
		edit  func(p, gp, tp map[string]any)
		opts  map[string]any
		field string // "" = equal
	}{
		{"equal", func(p, gp, tp map[string]any) {}, split, ""},
		{"another host", func(p, gp, tp map[string]any) { gp["host_node"] = "node-2" }, split, "placement[0].role"},
		{"the twin serves as a helper", func(p, gp, tp map[string]any) { obj(list(tp["placement"])[0])["role"] = "helper" }, split, "placement[0].role"},
		{"other weights than tensor_split", func(p, gp, tp map[string]any) { p["tensor_split"] = []any{34, 33, 33} }, split, "placement[0].share (the twin's weight)"},
		{"no tensor_split", func(p, gp, tp map[string]any) { delete(p, "tensor_split") }, split, "Go's shares are known (one node, or a tensor_split weight per node)"},
		{"fewer weights than nodes", func(p, gp, tp map[string]any) { p["tensor_split"] = []any{1, 1} }, split, "Go's shares are known (one node, or a tensor_split weight per node)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, gp, tp := splitProfile(), splitGoPlan(), splitTwinPlan(splitNeeds)
			c.edit(p, gp, tp)
			pc := comparePlans("beta", p, gp, tp, c.opts)
			if c.field == "" && !pc.Equal || c.field != "" && !slices.ContainsFunc(pc.Differences, func(d PlanDiff) bool { return d.Field == c.field }) {
				t.Fatalf("equal %v, differences %+v", pc.Equal, pc.Differences)
			}
		})
	}
}

// ---- capture and compare ----

func TestCaptureAndCompare(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	ca, cb := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")

	// not loaded: refused, nothing loaded
	code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca)
	if code != 1 || !strings.Contains(errs, "not loaded") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// --load needs --apply
	code, _, errs = tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca, "--load")
	if code != 1 || !strings.Contains(errs, "give --apply too") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// loaded by the tool, captured, unloaded
	code, _, errs = tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca, "--load", "--apply")
	if code != 0 || len(f.insts) != 0 || !slices.Contains(f.calls, "POST /api/load") || !slices.Contains(f.calls, "POST /api/unload") {
		t.Fatalf("exit %d, instances %v, calls %v: %s", code, f.insts, f.calls, errs)
	}
	// already loaded: captured as it is, left loaded
	f.profiles["alpha--script"] = map[string]any{"kind": "script", "script": madeScript(t, f)}
	f.insts["alpha--script"] = f.instance("alpha--script", twinCmd)
	code, _, errs = tool(t, "capture", "--api", url, "--profile", "alpha--script", "--out", cb)
	if code != 0 || f.insts["alpha--script"] == nil {
		t.Fatalf("exit %d: %s", code, errs)
	}
	a, _ := readCapture(ca)
	if a.Roles[0].Program != "llama-server" || a.Roles[0].Removed["port"] != "50061" || !slices.Contains(a.Roles[0].Argv, `{"enable_thinking": false}`) {
		t.Fatalf("capture %+v", a.Roles[0])
	}

	// equal argv, env not exposed: incomplete (exit 3), never "equal"
	code, out, _ := tool(t, "compare", "--api", url, "--a", ca, "--b", cb)
	res := decode[CompareOut](t, out)
	if code != 3 || res.Result != "incomplete" || res.Argv != "equal" || res.Env != "not exposed" || len(res.Allowed) != 2 {
		t.Fatalf("exit %d: %+v", code, res)
	}
	// a changed argument: differ (exit 1)
	c, _ := readCapture(cb)
	c.Roles[0].Argv[len(c.Roles[0].Argv)-1] = "1"
	b, _ := json.Marshal(c)
	if err := os.WriteFile(cb, b, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = tool(t, "compare", "--api", url, "--a", ca, "--b", cb)
	if res = decode[CompareOut](t, out); code != 1 || res.Argv != "differ" || len(res.Differences) != 1 {
		t.Fatalf("exit %d: %+v", code, res)
	}
}

func TestLoadRefusesWhenTheFleetIsBusy(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI)
		says  string
	}{
		{"loaded on the node", func(f *fakeAPI) {
			in := f.instance("other", "llama-server")
			in["host_node"], in["nodes"] = "node-9", []any{map[string]any{"id": "node-1"}}
			f.insts["other"] = in
		}, "other is loaded on node-1"},
		{"queued", func(f *fakeAPI) { f.queue = []map[string]any{{"profile": "other"}} }, "queued"},
		{"already loaded", func(f *fakeAPI) { f.insts["alpha"] = f.instance("alpha", goCmd) }, "already loaded"},
		{"would evict", func(f *fakeAPI) { f.plans["alpha"]["victims"] = []any{map[string]any{"profile": "other"}} }, "never evicts"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			c.setup(f)
			code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(t.TempDir(), "a.json"), "--load", "--apply")
			if code != 1 || !strings.Contains(errs, c.says) || slices.Contains(f.calls, "POST /api/load") || slices.Contains(f.calls, "POST /api/unload") {
				t.Fatalf("exit %d, calls %v: %s", code, f.calls, errs)
			}
		})
	}
}

func TestCommandSplit(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"a b  c", []string{"a", "b", "c"}},
		{`x '{"k": 1}' ''`, []string{"x", `{"k": 1}`, ""}},
		{`x 'it'\''s'`, []string{"x", "it's"}},
	} {
		got, err := splitCommand(c.in)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%q: %q %v, want %q", c.in, got, err, c.want)
		}
	}
	if _, err := splitCommand("x 'open"); err == nil {
		t.Error("an unclosed quote was accepted")
	}
}

// ---- ask ----

func TestAsk(t *testing.T) {
	f, url := fleet(t)
	prompt := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(prompt, []byte("In three sentences, explain why the sky is blue."), 0o644); err != nil {
		t.Fatal(err)
	}
	f.insts["alpha"] = f.instance("alpha", goCmd)
	code, out, errs := tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt, "--max-tokens", "512")
	res := decode[AskOut](t, out)
	if code != 0 || !res.Comparable || len(res.Runs) != 2 || res.Runs[0].PromptTokens != 26 || *res.Runs[0].DecodeTokPerS != 18.25 {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	// the request names the model, the messages, the seed, stream and the
	// length cap: no sampling field
	for _, c := range f.chats {
		var keys []string
		for k := range c {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"max_tokens", "messages", "model", "seed", "stream"}) {
			t.Fatalf("request fields %v", keys)
		}
	}
	// output that varies with the same seed: not comparable (exit 3)
	f.answers["alpha"] = func(n int) string { return fmt.Sprintf("answer %d", n) }
	code, out, _ = tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt)
	if res = decode[AskOut](t, out); code != 3 || res.Result != "not comparable" {
		t.Fatalf("exit %d: %+v", code, res)
	}
	// not loaded and no --load: refused, no request sent
	delete(f.insts, "alpha")
	n := len(f.chats)
	if code, _, errs = tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt); code != 1 || len(f.chats) != n {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// ---- record, swap, unswap ----

// proven runs the whole proof for alpha against the fake and returns the
// record file.
func proven(t *testing.T, f *fakeAPI, url string, operator ...string) string {
	t.Helper()
	dir := t.TempDir()
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	write := func(name string, args ...string) string {
		code, out, errs := tool(t, args...)
		if code != 0 && code != 3 {
			t.Fatalf("%v: exit %d: %s", args, code, errs)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	plan := write("plan.json", "plan", "--api", url, "--profiles", "alpha")
	ca, cb := filepath.Join(dir, "a.cap"), filepath.Join(dir, "b.cap")
	write("ca.json", "capture", "--api", url, "--profile", "alpha", "--out", ca, "--load", "--apply")
	write("cb.json", "capture", "--api", url, "--profile", "alpha--script", "--out", cb, "--load", "--apply")
	cmp := write("cmp.json", "compare", "--api", url, "--a", ca, "--b", cb)
	prompt := filepath.Join(dir, "p.txt")
	_ = os.WriteFile(prompt, []byte("hello"), 0o644)
	askA := write("ask-a.json", "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt, "--load", "--apply")
	askB := write("ask-b.json", "ask", "--api", url, "--profile", "alpha--script", "--seed", "42", "--prompt-file", prompt, "--load", "--apply")
	rec := filepath.Join(dir, "record.jsonl")
	args := []string{"record", "--api", url, "--file", rec, "--profile", "alpha", "--plan", plan, "--compare", cmp,
		"--ask-a", askA, "--ask-b", askB, "--prompt-file", prompt, "--peaks-a", "5937,5940,5935", "--peaks-b", "5950,5948,5951", "--need", "6841"}
	for _, o := range operator {
		args = append(args, "--proof", o)
	}
	if code, _, errs := tool(t, args...); code != 0 {
		t.Fatal(errs)
	}
	return rec
}

var operatorPass = []string{"env=pass:both processes' environ read on the node, 26 names equal",
	"programs=pass:llama-server sha256 equal in the release folder and the engine build"}

func TestRecordAndSwapAndUnswap(t *testing.T) {
	f, url := fleet(t)
	original := llamaProfile()
	rec := proven(t, f, url, operatorPass...)
	recs, err := latestRecords(rec)
	if err != nil || !recs["alpha"].Pass {
		t.Fatalf("record %+v %v", recs["alpha"], err)
	}
	for _, n := range proofNames {
		if recs["alpha"].Proofs[n].Status != "pass" {
			t.Errorf("proof %s: %+v", n, recs["alpha"].Proofs[n])
		}
	}
	twin := f.profiles["alpha--script"]

	// dry run first: nothing written
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec); code != 0 || f.profiles["alpha--llama"] != nil {
		t.Fatalf("dry run: exit %d: %s", code, errs)
	}
	rev := f.revision
	code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
	if code != 0 || f.revision != rev+1 {
		t.Fatalf("swap: exit %d: %s", code, errs)
	}
	p, l := f.profiles["alpha"], f.profiles["alpha--llama"]
	if _, there := f.profiles["alpha--script"]; there {
		t.Fatal("the twin's name is still there")
	}
	if p["kind"] != "script" || p["stage"] != "production" || fmt.Sprint(p["aliases"]) != "[example]" || p["script"] != twin["script"] ||
		p["description"] != original["description"] {
		t.Fatalf("swapped P %v", p)
	}
	if l["stage"] != "test" || l["aliases"] != nil || l["model"] != "example.gguf" {
		t.Fatalf("P--llama %v", l)
	}

	// a second swap is refused: already swapped
	code, _, errs = tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
	if code != 1 || !strings.Contains(errs, "already swapped") {
		t.Fatalf("exit %d: %s", code, errs)
	}

	// unswap: the original body back under its name, the twin at stage test
	code, _, errs = tool(t, "unswap", "--api", url, "--profiles", "alpha", "--apply")
	if code != 0 || !sameBody(f.profiles["alpha"], original) || f.profiles["alpha--llama"] != nil || f.profiles["alpha--script"]["stage"] != "test" {
		t.Fatalf("unswap: exit %d: %s\n%v", code, errs, f.profiles["alpha"])
	}
}

func TestSwapRefusals(t *testing.T) {
	t.Run("env not exposed and not stated", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass[1]) // no env evidence
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "env not exposed") || f.profiles["alpha--llama"] != nil {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("twin changed after the record", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		f.profiles["alpha--script"]["description"] = "edited"
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "changed after the record") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("revision conflict", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		f.bumpBeforeImport = true
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "revision conflict") || f.profiles["alpha--llama"] != nil {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("no record line", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		f.profiles["beta"], f.profiles["beta--script"] = llamaProfile(), map[string]any{"kind": "script"}
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha,beta", "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, "no line for beta") || f.profiles["alpha--llama"] != nil {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("tool proofs are not stated by hand", func(t *testing.T) {
		_, url := fleet(t)
		if code, _, _ := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
			t.Fatal("make")
		}
		code, _, errs := tool(t, "record", "--api", url, "--file", filepath.Join(t.TempDir(), "r"), "--profile", "alpha", "--proof", "tokens=pass:trust me")
		if code != 1 || !strings.Contains(errs, "measures that proof itself") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
}

// TestSwapRechecksBeforeTheImport (review M3): swap compares the plans
// again just before its import and refuses on any difference, and swap
// and unswap refuse while P, P--script or P--llama is loaded, loading or
// queued, unloading nothing.
func TestSwapRechecksBeforeTheImport(t *testing.T) {
	swap := func(t *testing.T, f *fakeAPI, url, rec, cmd, says string) {
		t.Helper()
		f.calls = nil
		imports, insts := f.imports, len(f.insts)
		code, _, errs := tool(t, cmd, "--api", url, "--profiles", "alpha", "--record", rec, "--apply")
		if code != 1 || !strings.Contains(errs, says) || f.imports != imports || len(f.insts) != insts || slices.Contains(f.calls, "POST /api/unload") {
			t.Fatalf("exit %d, imports %d -> %d, calls %v: %s", code, imports, f.imports, f.calls, errs)
		}
	}
	t.Run("Go's need rose after the record", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])["will_take_mib"] = 7200
		swap(t, f, url, rec, "swap", "differ now (need on node-1 (device MiB) 7200 vs 6841)")
	})
	for _, c := range []struct{ name, profile, state string }{
		{"P loaded", "alpha", "ready"}, {"the twin loading", "alpha--script", "starting"}} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			rec := proven(t, f, url, operatorPass...)
			in := f.instance(c.profile, goCmd)
			in["state"] = c.state
			f.insts[c.profile] = in
			swap(t, f, url, rec, "swap", c.profile+" is "+c.state)
		})
	}
	t.Run("P queued", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		f.queue = []map[string]any{{"profile": "alpha"}}
		swap(t, f, url, rec, "swap", "alpha is queued")
	})
	t.Run("unswap", func(t *testing.T) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"); code != 0 {
			t.Fatal(errs)
		}
		f.plans["alpha--llama"], f.plans["alpha"] = goPlan(), twinPlan("b1")
		f.insts["alpha"] = f.instance("alpha", twinCmd)
		swap(t, f, url, rec, "unswap", "alpha is ready")
		delete(f.insts, "alpha")
		f.queue = []map[string]any{{"profile": "alpha--llama"}}
		swap(t, f, url, rec, "unswap", "alpha--llama is queued")
		// a plan difference does not hold an unswap back: it is the reason
		// for one; the answer says it
		f.queue = nil
		obj(list(obj(f.plans["alpha--llama"]["memory"])["nodes"])[0])["will_take_mib"] = 7200
		code, out, errs := tool(t, "unswap", "--api", url, "--profiles", "alpha", "--apply")
		res := decode[SwapOut](t, out)
		if code != 0 || f.profiles["alpha--llama"] != nil || !strings.Contains(strings.Join(res.Profiles[0].Notes, " "), "differ in 1 field(s)") {
			t.Fatalf("exit %d: %s\n%s", code, errs, out)
		}
	})
}

func TestMemoryProof(t *testing.T) {
	for _, c := range []struct {
		a, b []float64
		need float64
		want string
	}{
		{[]float64{5937}, []float64{6095}, 6841, "fail"},       // +2.7 %, no spread
		{[]float64{5937, 5937}, []float64{6040}, 6841, "pass"}, // +1.7 %
		{[]float64{5900, 6000}, []float64{6150}, 6841, "pass"}, // band 200 (twice the spread)
		{[]float64{6800, 6800}, []float64{6850}, 6841, "fail"}, // above the need
		{nil, []float64{1}, 1, "fail"},
	} {
		if got, ev := memoryProof(c.a, c.b, c.need); got != c.want {
			t.Errorf("%v %v %v: %s (%s), want %s", c.a, c.b, c.need, got, ev, c.want)
		}
	}
}
