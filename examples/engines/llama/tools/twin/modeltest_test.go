package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// twin test and swap --model-test (modeltest.go, launch.go): one live test
// per model file and llama build, and every check that needs no load for
// every profile.

const goodAnswer = "The capital of France is Paris. The Seine runs through it."

// family is a fake with two profiles of one model file (alpha at 64k and
// beta at 128k with thinking on) and one of another file (gamma), and their
// twins as make writes them. The twins' plans are rendered by their scripts.
func family(t *testing.T) (*fakeAPI, string) {
	t.Helper()
	f, url := fleet(t)
	f.render = true
	add := func(name string, edit func(p map[string]any)) {
		p := llamaProfile()
		delete(p, "aliases")
		edit(p)
		f.profiles[name] = p
		gp := goPlan()
		gp["ctx"] = p["ctx"]
		f.plans[name], f.plans[name+"--script"], f.plans[name+"--llama"] = gp, twinPlan("b1"), gp
		f.cmds[name+"--script"] = twinCmd
	}
	f.answers["alpha--script"] = func(int) string { return goodAnswer }
	add("beta", func(p map[string]any) {
		p["ctx"], p["extra_args"] = 131072, []any{"--chat-template-kwargs", `{"enable_thinking": true}`, "-t", "6"}
	})
	add("gamma", func(p map[string]any) { p["model"] = "other.gguf" })
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha,beta,gamma", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	return f, url
}

func runModelTest(t *testing.T, url, file, name string) (int, map[string]any, string) {
	t.Helper()
	code, out, errs := tool(t, "test", name, "--api", url, "--file", file, "--apply")
	var v map[string]any
	if out != "" {
		v = decode[map[string]any](t, out)
	}
	return code, v, errs
}

func lineCount(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("\n"))
}

// One test of alpha swaps alpha and beta: one load, one request, one
// unload, and nothing loaded for beta.
func TestOneModelTestSwapsEveryProfileOfTheModel(t *testing.T) {
	f, url := family(t)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	// without --apply: refused, nothing loaded
	if code, _, errs := tool(t, "test", "alpha", "--api", url, "--file", file); code != 1 || !strings.Contains(errs, "give --apply") || f.loads != 0 {
		t.Fatalf("exit %d, loads %d: %s", code, f.loads, errs)
	}
	code, v, errs := runModelTest(t, url, file, "alpha")
	if code != 0 || v["pass"] != true || f.loads != 1 || len(f.chats) != 1 || len(f.insts) != 0 || lineCount(t, file) != 1 {
		t.Fatalf("exit %d, loads %d, requests %d, loaded %v: %s\n%v", code, f.loads, len(f.chats), f.insts, errs, v)
	}
	m := obj(v["model"])
	size, _ := fnum(m["size_bytes"])
	if str(v["format"]) != "twin-model-test/1" || str(m["file"]) != "example.gguf" || size != 4096 || str(v["build"]) != "b1" ||
		str(v["library_sha256"]) != toolLibrary() || str(obj(v["answer"])["content"]) != goodAnswer || str(obj(v["answer"])["finish_reason"]) != "stop" {
		t.Fatalf("the record: %v", v)
	}
	// the request names the twin, the message, stream and the length cap: no
	// sampling field, no seed
	if keys := sortedKeys(f.chats[0]); !slices.Equal(keys, []string{"max_tokens", "messages", "model", "stream"}) || str(f.chats[0]["model"]) != "alpha--script" {
		t.Fatalf("the request: %v", f.chats[0])
	}
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha,beta", "--model-test", file); code != 0 || f.profiles["beta--llama"] != nil {
		t.Fatalf("dry run: exit %d: %s", code, errs)
	}
	rev := f.revision
	code, out, errs := tool(t, "swap", "--api", url, "--profiles", "alpha,beta", "--model-test", file, "--apply")
	if code != 0 || f.revision != rev+1 || f.loads != 1 || len(f.chats) != 1 {
		t.Fatalf("swap: exit %d, loads %d: %s", code, f.loads, errs)
	}
	for _, n := range []string{"alpha", "beta"} {
		if kindOf(f.profiles[n]) != "script" || kindOf(f.profiles[n+"--llama"]) != "llama" || f.profiles[n+"--script"] != nil {
			t.Fatalf("%s not swapped", n)
		}
	}
	if !strings.Contains(out, "model test of alpha--script") {
		t.Fatalf("the swap does not name its model test: %s", out)
	}
	// the way back is unchanged, and the same test still counts for the
	// twins it puts back
	if code, _, errs := tool(t, "unswap", "--api", url, "--profiles", "alpha,beta", "--apply"); code != 0 {
		t.Fatalf("unswap: %s", errs)
	}
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file, "--apply"); code != 0 {
		t.Fatalf("swap after unswap: %s", errs)
	}
}

// What makes a model test fail. The model is unloaded, the line is kept
// with pass false, and a swap refuses it.
func TestModelTestFails(t *testing.T) {
	onEvent := func(typ string, edit func(e map[string]any)) func(f *fakeAPI) {
		return func(f *fakeAPI) {
			f.onEvent = func(e map[string]any) map[string]any {
				if e["type"] == typ {
					edit(e)
				}
				return e
			}
		}
	}
	drop := func(typ string) func(f *fakeAPI) {
		return func(f *fakeAPI) {
			f.onEvent = func(e map[string]any) map[string]any {
				if e["type"] == typ {
					return nil
				}
				return e
			}
		}
	}
	answer := func(s string) func(f *fakeAPI) {
		return func(f *fakeAPI) { f.answers["alpha--script"] = func(int) string { return s } }
	}
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI)
		says  string
	}{
		{"an empty answer", answer("  \n"), "the answer is empty"},
		{"an answer beside the question", answer("I like long walks and good weather."), "does not name Paris"},
		{"too short", answer("Paris"), "word(s)"},
		{"one word over and over", answer("Paris is the the the the the the the the the the the the capital"), "over and over"},
		{"cut at the length cap", func(f *fakeAPI) { f.finish = "length" }, `finish_reason "length"`},
		{"the load did not end ready", onEvent("loadFinished", func(e map[string]any) { obj(e["data"])["outcome"] = "failed" }), `outcome "failed"`},
		{"no loadFinished event", drop("loadFinished"), "no loadFinished event"},
		{"loaded on another node", onEvent("loadFinished", func(e map[string]any) { e["nodes"] = []any{"node-2"} }), "the history names [node-2]"},
		{"a warning during the load", onEvent("loadFinished", func(e map[string]any) { e["severity"] = "warn" }), "warn event loadFinished"},
		{"no instanceUnloaded event", drop("instanceUnloaded"), "no instanceUnloaded event"},
		{"unloaded for another reason", onEvent("instanceUnloaded", func(e map[string]any) { obj(e["data"])["reason"] = "eviction" }), `reason "eviction"`},
		{"did not end normally", onEvent("instanceUnloaded", func(e map[string]any) { obj(e["data"])["ended_normally"] = false }), "did not end normally"},
		{"the unload of another instance", onEvent("instanceUnloaded", func(e map[string]any) { e["instance_key"] = "in-x" }), "no instanceUnloaded event"},
		{"the instance runs on another node", func(f *fakeAPI) {
			f.onLoad = func() {
				in := f.insts["alpha--script"]
				in["host_node"], in["nodes"] = "node-2", []any{map[string]any{"id": "node-2"}}
				obj(list(obj(in["script"])["roles"])[0])["node"] = "node-2"
			}
		}, "runs on [node-2]"},
		{"the twin edited during the test", func(f *fakeAPI) { f.onLoad = func() { f.profiles["alpha--script"]["ttl"] = "1m" } }, "changed during the test"},
		{"the build's programs replaced during the test", func(f *fakeAPI) {
			f.onLoad = func() { f.llama = map[string]map[string]string{"b1": {"linux-x86_64-cuda": "new"}} }
		}, "programs of llama build b1 changed during the test"},
		{"the model file replaced during the test", func(f *fakeAPI) { f.onLoad = func() { f.models["example.gguf"] = [2]int64{4097, 1700000000000} } }, "changed during the test"},
	} {
		t.Run(c.name, func(t *testing.T) {
			quickHistory(t)
			f, url := family(t)
			c.setup(f)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			code, v, errs := runModelTest(t, url, file, "alpha")
			why, _ := json.Marshal(v["why"])
			if code != 1 || v["pass"] != false || !strings.Contains(errs, c.says) || len(why) < 5 || len(f.insts) != 0 || lineCount(t, file) != 1 {
				t.Fatalf("exit %d, loaded %v, lines %d: %s\n%v", code, f.insts, lineCount(t, file), errs, v)
			}
			f.models["example.gguf"] = [2]int64{4096, 1700000000000}
			f.profiles["alpha--script"]["ttl"] = f.profiles["beta--script"]["ttl"]
			f.llama["b1"] = map[string]string{"linux-x86_64-cuda": "d1c", "linux-x86_64-vulkan": "d1v"}
			code, _, errs = tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file, "--apply")
			if code != 1 || !strings.Contains(errs, "did not pass") || f.profiles["beta--llama"] != nil {
				t.Fatalf("swap on a failed test: exit %d: %s", code, errs)
			}
		})
	}
}

// A test made with another library than the tool's does not count.
func TestModelTestOfAnotherLibrary(t *testing.T) {
	f, url := family(t)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
		t.Fatal(errs)
	}
	tests, err := readModelTests(file)
	if err != nil {
		t.Fatal(err)
	}
	tests[0].LibrarySHA256 = "another"
	if err := appendRecord(file, &tests[0]); err != nil {
		t.Fatal(err)
	}
	code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file, "--apply")
	if code != 1 || !strings.Contains(errs, "the library changed since the model test") || f.profiles["beta--llama"] != nil {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// The newest line of a model and build counts: a failed test after a passed
// one stops the swap, and a passed one after it allows it again.
func TestTheNewestModelTestCounts(t *testing.T) {
	f, url := family(t)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	for i, bad := range []bool{false, true, false} {
		f.finish = map[bool]string{true: "length"}[bad]
		if code, _, errs := runModelTest(t, url, file, "alpha"); (code != 0) != bad {
			t.Fatalf("test %d: exit %d: %s", i, code, errs)
		}
		if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file); (code != 0) != bad {
			t.Fatalf("swap after test %d: exit %d: %s", i, code, errs)
		}
	}
}

// A test that cannot run loads nothing and writes no line: the node is
// busy, or a check that needs no load fails first.
func TestModelTestRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI)
		says  string
	}{
		{"another client's model on the node", func(f *fakeAPI) { f.insts["other"] = f.instance("other", goCmd) }, "never evicts"},
		{"queued requests", func(f *fakeAPI) { f.queue = []map[string]any{{"profile": "other"}} }, "queued"},
		{"the twin is loaded already", func(f *fakeAPI) { f.insts["alpha--script"] = f.instance("alpha--script", twinCmd) }, "already loaded"},
		{"no twin", func(f *fakeAPI) { delete(f.profiles, "alpha--script") }, "make it first"},
		{"already swapped", func(f *fakeAPI) { f.profiles["alpha--llama"] = llamaProfile(); f.profiles["alpha"]["kind"] = "script" }, "already swapped"},
		{"a setting changed since make", func(f *fakeAPI) { f.settings["ctx_checkpoints"] = 8 }, "script would change too"},
		{"Go's figure moved since make", func(f *fakeAPI) {
			obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])["will_take_mib"] = 7000
		}, "twin make --refresh"},
		{"another library in the build", func(f *fakeAPI) { f.libs["b1"] = "another library" }, "this twin tool was built with sha256"},
		{"no event history", func(f *fakeAPI) { f.historyOff = true }, "keeps no event history"},
		{"the model file is not known", func(f *fakeAPI) { delete(f.models, "example.gguf") }, "example.gguf"},
		{"the model file is listed as missing", func(f *fakeAPI) { f.models["example.gguf"] = [2]int64{0, 0} }, "does not exist"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := family(t)
			c.setup(f)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			code, _, errs := runModelTest(t, url, file, "alpha")
			if code != 1 || !strings.Contains(errs, c.says) || f.loads != 0 || len(f.chats) != 0 || lineCount(t, file) != 0 || slices.Contains(f.calls, "POST /api/unload") {
				t.Fatalf("exit %d, loads %d, lines %d: %s", code, f.loads, lineCount(t, file), errs)
			}
		})
	}
}

// swap --model-test imports nothing when the test does not cover a profile
// or stopped counting, or when a check that needs no load fails for ANY
// profile of the call, tested or not.
func TestSwapByModelTestRefusals(t *testing.T) {
	for _, c := range []struct {
		name     string
		profiles string
		setup    func(f *fakeAPI)
		says     string
	}{
		{"another model file", "beta,gamma", func(f *fakeAPI) {}, "no model test of other.gguf on llama build b1"},
		{"the model file replaced: size", "beta", func(f *fakeAPI) { f.models["example.gguf"] = [2]int64{4097, 1700000000000} }, "example.gguf changed since"},
		{"the model file replaced: time", "beta", func(f *fakeAPI) { f.models["example.gguf"] = [2]int64{4096, 1700000000009} }, "example.gguf changed since"},
		{"another build", "beta", func(f *fakeAPI) {
			b := f.profiles["beta--script"]
			b["engines"] = map[string]any{"llama": "b2"}
			obj(b["options"])["figures_build"] = "b2"
		}, "no model test of example.gguf on llama build b2"},
		{"the build's programs replaced", "beta", func(f *fakeAPI) {
			f.llama["b1"] = map[string]string{"linux-x86_64-cuda": "new", "linux-x86_64-vulkan": "d1v"}
		}, "programs of llama build b1 changed since"},
		{"the build's library replaced", "beta", func(f *fakeAPI) { f.libs["b1"] = "another library" }, "this twin tool was built with sha256"},
		{"a setting changed", "beta", func(f *fakeAPI) { f.settings["ctx_checkpoints"] = 8 }, "script would change too"},
		{"Go's figure moved", "alpha,beta", func(f *fakeAPI) {
			obj(list(obj(f.plans["beta"]["memory"])["nodes"])[0])["will_take_mib"] = 7000
		}, "twin make --refresh"},
		{"plan parity", "beta", func(f *fakeAPI) { f.plans["beta--script"]["host_node"] = "node-2" }, "host_node"},
		{"the untested twin's script edited", "beta", func(f *fakeAPI) {
			b := f.profiles["beta--script"]
			b["script"] = str(b["script"]) + "\n# edited\n"
		}, "script would change too"},
		{"an untested twin's option edited", "beta", func(f *fakeAPI) { obj(f.profiles["beta--script"]["options"])["extra_arg_4"] = "8" }, "option extra_arg_4 would change too"},
		{"loaded", "beta", func(f *fakeAPI) { f.insts["beta"] = f.instance("beta", goCmd) }, "never unloads to make room"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := family(t)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
				t.Fatal(errs)
			}
			c.setup(f)
			rev := f.revision
			code, _, errs := tool(t, "swap", "--api", url, "--profiles", c.profiles, "--model-test", file, "--apply")
			if code != 1 || !strings.Contains(errs, c.says) || f.revision != rev {
				t.Fatalf("exit %d, revision %d -> %d: %s", code, rev, f.revision, errs)
			}
		})
	}
}

// Every profile's launch is compared without a load: a plan whose command
// line or environment is not Go's is refused by the swap and by the test,
// though twin plan sees nothing.
func TestLaunchIsComparedWithoutALoad(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(role map[string]any)
		says string
	}{
		{"another argument", func(r map[string]any) { a := r["args"].([]string); a[len(a)-1] = "8" }, "launch argv"},
		{"one argument more", func(r map[string]any) { r["args"] = append(r["args"].([]string), "--mlock") }, "--mlock"},
		{"another environment value", func(r map[string]any) { r["env"] = map[string]string{"LLAMA_RPC_FILE_LOAD": "0"} }, "LLAMA_RPC_FILE_LOAD"},
		{"one variable more", func(r map[string]any) {
			r["env"] = map[string]string{"LLAMA_RPC_FILE_LOAD": "required", "X_Y": "1"}
		}, "X_Y"},
		{"one empty variable more", func(r map[string]any) {
			r["env"] = map[string]string{"LLAMA_RPC_FILE_LOAD": "required", "X_EMPTY": ""}
		}, "X_EMPTY"},
		{"another program", func(r map[string]any) { r["program"] = "rpc-server" }, "rpc-server"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := family(t)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
				t.Fatal(errs)
			}
			// what the scheduler would plan for the two, then beta's edited
			if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha,beta"); code != 0 {
				t.Fatal(errs)
			}
			f.render = false
			c.edit(obj(list(obj(f.plans["beta--script"]["script"])["roles"])[0]))
			if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "beta"); code != 0 {
				t.Fatalf("plan parity already sees it: %s", errs)
			}
			code, out, errs := tool(t, "swap", "--api", url, "--profiles", "alpha,beta", "--model-test", file, "--apply")
			if code != 1 || !strings.Contains(errs, "launch") || !strings.Contains(errs, c.says) || f.profiles["alpha--llama"] != nil {
				t.Fatalf("swap: exit %d: %s\n%s", code, errs, out)
			}
			loads := f.loads
			if code, _, errs := runModelTest(t, url, file, "beta"); code != 1 || !strings.Contains(errs, "launch") || f.loads != loads {
				t.Fatalf("test: exit %d: %s", code, errs)
			}
		})
	}
}

// One of --record and --model-test, never both or none, and no flag that
// lifts a check beside --model-test.
func TestSwapTakesOneProofPath(t *testing.T) {
	f, url := family(t)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
		t.Fatal(errs)
	}
	garbled := filepath.Join(t.TempDir(), "garbled")
	if err := os.WriteFile(garbled, []byte("{\"format\":\"twin-model-test/2\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		says string
	}{
		{nil, "--record is required"},
		{[]string{"--model-test", file, "--record", file}, "not both"},
		{[]string{"--model-test", file, "--accept-static-needs", "beta"}, "--accept-static-needs does not go with --model-test"},
		{[]string{"--model-test", filepath.Join(t.TempDir(), "none")}, "none"},
		{[]string{"--model-test", garbled}, "not a model test line"},
	} {
		code, _, errs := tool(t, append([]string{"swap", "--api", url, "--profiles", "beta", "--apply"}, c.args...)...)
		if code != 1 || !strings.Contains(errs, c.says) || f.profiles["beta--llama"] != nil {
			t.Fatalf("%v: exit %d: %s", c.args, code, errs)
		}
	}
	// a model test line is not a six-proof record line
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--record", file, "--apply"); code != 1 || !strings.Contains(errs, "not a record line") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// The swap's own gates hold on a model test too: a split twin while the
// fill reserve is on, and static needs on a shared-memory node. With the
// reserve off a split twin is still refused, because its launch is not
// compared without a load.
func TestSwapByModelTestKeepsTheGates(t *testing.T) {
	for _, c := range []struct {
		name    string
		reserve int
		says    string
	}{
		{"a split twin, the reserve on", 8, "split.star does not follow observed peaks"},
		{"a split twin, the reserve off", 0, "one-node twin only"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := splitFleet(t)
			f.settings["fill_reserve_kib_per_token"] = c.reserve
			f.models["split.gguf"] = [2]int64{9, 9}
			for _, r := range list(obj(f.plans["beta"]["memory"])["nodes"]) {
				obj(r)["shared"] = false // the static needs gate is the next case
			}
			if code, _, errs := tool(t, "make", "--api", url, "--profiles", "beta", "--build", "b1", "--n-layer", "beta=64", "--apply"); code != 0 {
				t.Fatal(errs)
			}
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			if err := appendRecord(file, &ModelTest{Format: modelTestFormat, Twin: "beta--script", Model: ModelFile{"split.gguf", 9, 9}, Build: "b1", Platform: "linux-x86_64-cuda",
				Programs: f.llama["b1"], LibrarySHA256: toolLibrary(), Pass: true}); err != nil {
				t.Fatal(err)
			}
			code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file, "--apply")
			if code != 1 || !strings.Contains(errs, c.says) || f.profiles["beta--llama"] != nil {
				t.Fatalf("exit %d: %s", code, errs)
			}
			// and a split twin is not tested either
			if code, _, errs := runModelTest(t, url, file, "beta"); code != 1 || !strings.Contains(errs, "one-node twin only") || f.loads != 0 {
				t.Fatalf("test: exit %d, loads %d: %s", code, f.loads, errs)
			}
		})
	}
	t.Run("static needs on shared memory", func(t *testing.T) {
		f, url := family(t)
		file := filepath.Join(t.TempDir(), "tests.jsonl")
		if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
			t.Fatal(errs)
		}
		obj(list(obj(f.plans["beta"]["memory"])["nodes"])[0])["shared"] = true
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file, "--apply")
		if code != 1 || !strings.Contains(errs, "static needs (no buffers_mib)") || f.profiles["beta--llama"] != nil {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
}
