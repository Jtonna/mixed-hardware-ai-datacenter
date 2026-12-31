package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// twin test (modeltest.go): one live test of a profile, after every check that
// needs no load.

const goodAnswer = "The capital of France is Paris. The Seine runs through it."

// family is fleet with alpha answering the test's question, and its plan
// rendered by its own script.
func family(t *testing.T) (*fakeAPI, string) {
	t.Helper()
	f, url := fleet(t)
	f.render = true
	f.answers["alpha"] = func(int) string { return goodAnswer }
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

// One test: one load, one request, one unload, one line.
func TestModelTestPasses(t *testing.T) {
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
	if v["platform"] != "linux-x86_64-cuda" || !strings.Contains(errs, "passed on [node-1] (platform linux-x86_64-cuda)") {
		t.Errorf("the platform: %v %s", v["platform"], errs)
	}
	m := obj(v["model"])
	size, _ := fnum(m["size_bytes"])
	if str(v["format"]) != "twin-model-test/1" || str(v["twin"]) != "alpha" || str(m["file"]) != "example.gguf" || size != 4096 || str(v["build"]) != "b1" ||
		str(v["library_sha256"]) != toolLibrary() || str(obj(v["answer"])["content"]) != goodAnswer || str(obj(v["answer"])["finish_reason"]) != "stop" {
		t.Fatalf("the record: %v", v)
	}
	// the request names the profile, the message, stream and the length cap:
	// no sampling field, no seed
	if keys := sortedKeys(f.chats[0]); !slices.Equal(keys, []string{"max_tokens", "messages", "model", "stream"}) || str(f.chats[0]["model"]) != "alpha" {
		t.Fatalf("the request: %v", f.chats[0])
	}
}

// A file that holds something else is not added to, and nothing is loaded.
func TestModelTestWantsItsOwnFile(t *testing.T) {
	f, url := family(t)
	file := filepath.Join(t.TempDir(), "garbled")
	if err := os.WriteFile(file, []byte("{\"format\":\"twin-model-test/2\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runModelTest(t, url, file, "alpha"); code != 1 || !strings.Contains(errs, "not a model test line") || f.loads != 0 || lineCount(t, file) != 1 {
		t.Fatalf("exit %d, loads %d: %s", code, f.loads, errs)
	}
}

// What makes a model test fail. The model is unloaded, and the line is kept
// with pass false.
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
		return func(f *fakeAPI) { f.answers["alpha"] = func(int) string { return s } }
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
				in := f.insts["alpha"]
				in["host_node"], in["nodes"] = "node-2", []any{map[string]any{"id": "node-2"}}
				obj(list(obj(in["script"])["roles"])[0])["node"] = "node-2"
			}
		}, "runs on [node-2]"},
		{"the profile edited during the test", func(f *fakeAPI) { f.onLoad = func() { f.profiles["alpha"]["ttl"] = "1m" } }, "changed during the test"},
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
		})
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
		{"another client's model on the node", func(f *fakeAPI) { f.insts["other"] = f.instance("other", serverCmd) }, "never evicts"},
		{"queued requests", func(f *fakeAPI) { f.queue = []map[string]any{{"profile": "other"}} }, "queued"},
		{"it is loaded already", func(f *fakeAPI) { f.insts["alpha"] = f.instance("alpha", serverCmd) }, "already loaded"},
		{"the node's platform is not known", func(f *fakeAPI) { delete(f.platforms, "node-1") }, "platform of node node-1"},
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

// quickHistory makes a test wait no time for an event that never comes.
func quickHistory(t *testing.T) {
	old := historyWait
	historyWait = 0
	t.Cleanup(func() { historyWait = old })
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
	f.insts["alpha"] = f.instance("alpha", serverCmd)
	f.event("loadFinished", "alpha", 1, map[string]any{"outcome": "ready"})
	f.mu.Unlock()
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.event("instanceUnloaded", "alpha", 2, map[string]any{"reason": "api", "ended_normally": true})
	}()
	at, _ := time.Parse(time.RFC3339, "2026-12-28T08:00:00Z")
	why, _, err := loadFaults(t.Context(), c, "alpha", at, []string{"node-1"}, 10*time.Millisecond, func(historyEvent) *Learned { return nil })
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
