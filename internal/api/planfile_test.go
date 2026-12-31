package api

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/usage"
)

// planFileEnv is scriptDelEnv with the history, the request log and the
// benchmarks on.
func planFileEnv(t *testing.T) *scriptDelEnv {
	t.Helper()
	hist := openStore(t)
	reqs := usage.Open(usage.Options{Dir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { reqs.Close() })
	se := newScriptDelEnv(t, func(so *scheduler.Options, o *Options) {
		so.History, o.History, o.Requests = hist, hist, usage.NewRecorder(reqs)
	})
	m, err := bench.NewManager(bench.ManagerOptions{Store: se.bs, API: &bench.HTTPAPI{Base: se.front.URL}, Version: "t",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), IdlePoll: 5 * time.Millisecond, LoadPoll: 5 * time.Millisecond, ProfileOK: se.api.profileOK})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	t.Cleanup(func() { cancel(); m.Stop(context.Background()) })
	se.api.opts.Bench, se.api.opts.benchLocalOK = m, true
	return se
}

// twoFiles is toyFileScript with a second file, named first.
var twoFiles = strings.Replace(toyScriptFor(`engine("toy")`), "    f = ", "    files.path(req.options[\"aux\"])\n    f = ", 1)

const noFiles = `
def plan(req, fleet):
    r = role("n1", engine("toy"), program = "server", args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 1000, ram_mib = 10), name = "serve")
    return plan([r], api = "chat", health = "/health", keep = "on_demand", ready_timeout_s = 60)
`

// runLoadOnly runs a load-only benchmark of profile to its end and returns
// the run's id and its step.
func (se *scriptDelEnv) runLoadOnly(profile string) (string, map[string]any) {
	se.t.Helper()
	for _, c := range [][2]string{
		{"/api/bench/benchmarks", `{"id":"b-` + profile + `","profile":"` + profile + `","phases":[{"type":"load"},{"type":"unload"}]}`},
		{"/api/bench/suites", `{"id":"s-` + profile + `","benchmarks":["b-` + profile + `"],"cooldown_s":0,"only_when_idle":false}`},
	} {
		if st, b, _ := se.do("POST", c[0], c[1]); st != 201 {
			se.t.Fatalf("%s: %d %s", c[0], st, b)
		}
	}
	st, b, _ := se.do("POST", "/api/bench/suites/s-"+profile+"/run", "")
	if st != 202 {
		se.t.Fatalf("run: %d %s", st, b)
	}
	id := jsonOf(se.t, b)["id"].(string)
	var d map[string]any
	eventually(se.t, "run of "+profile+" ended", func() bool {
		_, b, _ := se.do("GET", "/api/bench/runs/"+id, "")
		d = jsonOf(se.t, b)
		return d["state"] == "completed" || d["state"] == "failed"
	})
	if d["state"] != "completed" {
		se.t.Fatalf("run of %s: %v", profile, d)
	}
	return id, jmap(jlist(d["steps"])[0])
}

// A script profile's instance, history events, request rows and benchmark
// steps carry the file its plan names, as a profile's model is written: the
// script twins of TestStatusNamesTheModelFile, TestSchedulerEventsNameTheModelFile
// and TestRunNamesTheModelFile. The largest of two; none for a plan without a file.
func TestScriptProfile_ModelFileFromItsPlan(t *testing.T) {
	se := planFileEnv(t)
	if err := os.Mkdir(filepath.Join(se.dir, "folder-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	se.file("folder-a/file-a.gguf", "GGUF-the-larger-one")
	se.file("file-b.gguf", "GGUF-small")
	se.profile("m-one", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "folder-a/file-a"}})
	se.profile("m-two", map[string]any{"kind": "script", "script": twoFiles, "options": map[string]any{"aux": "file-b.gguf", "weights": "folder-a/file-a.gguf"}})
	se.profile("m-none", map[string]any{"kind": "script", "script": noFiles})

	for id, want := range map[string]string{"m-one": "folder-a/file-a.gguf", "m-two": "folder-a/file-a.gguf", "m-none": ""} {
		se.load(id)
		found := false
		for _, i := range jlist(getJSONBody(t, se.env, "/api/status")["instances"]) {
			if im := jmap(i); im["profile"] == id {
				found = true
				if jstr(im["model_file"]) != want {
					t.Errorf("%s: status %v, want %q", id, im["model_file"], want)
				}
			}
		}
		if !found {
			t.Errorf("%s: no instance", id)
		}
		if resp := se.post("/upstream/"+id+"/v1/chat/completions", chat(id)); resp.StatusCode != 200 {
			t.Errorf("%s: upstream %d", id, resp.StatusCode)
		}
		eventually(t, "the request rows of "+id, func() bool {
			rows := listRequests(t, se.env, "?profile="+id).Requests
			return len(rows) == 2 && rows[0].Status == usage.StatusDone && rows[1].Status == usage.StatusDone
		})
		for _, r := range listRequests(t, se.env, "?profile="+id).Requests {
			if r.ModelFile != want {
				t.Errorf("%s: request row %s %q, want %q", id, r.Kind, r.ModelFile, want)
			}
		}
		if err := se.sched.UnloadFor(context.Background(), id, true, "test"); err != nil {
			t.Fatal(err)
		}
		eventually(t, id+" unloaded", func() bool {
			return len(jlist(getJSONBody(t, se.env, "/api/history?type=instanceUnloaded&profile="+id)["events"])) == 1
		})
		_, step := se.runLoadOnly(id)
		if step["outcome"] != "ready" || jstr(step["model_file"]) != want {
			t.Errorf("%s: step %v %v, want %q", id, step["outcome"], step["model_file"], want)
		}
		seen := map[string]bool{}
		for _, x := range jlist(getJSONBody(t, se.env, "/api/history?profile="+id)["events"]) {
			ev := jmap(x)
			if typ := jstr(ev["type"]); !strings.HasPrefix(typ, "bench") {
				seen[typ] = true
				if jstr(ev["model_file"]) != want {
					t.Errorf("%s: event %s %v, want %q", id, typ, ev["model_file"], want)
				}
			}
		}
		if !seen["loadStarted"] || !seen["loadFinished"] || !seen["instanceUnloaded"] {
			t.Errorf("%s: events seen %v", id, seen)
		}
	}
}

// A script profile's new runs are in the group of the file's runs made under
// a built-in profile (by_model_nodes, results/models), and the runs the
// Models page's panel asks for by file hold them: the script twins of
// TestRunNamesTheModelFile's group and TestBenchResultsByModelAndTaskCount. A stored
// step without a file stays so.
func TestScriptProfile_BenchmarksGroupByItsFile(t *testing.T) {
	se := planFileEnv(t)
	se.file("file-a.gguf", "GGUF-weights")
	se.profile("m-a", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "file-a"}})
	for id, file := range map[string]string{"r-builtin": "file-a.gguf", "r-old": ""} {
		profile := map[string]string{"r-builtin": "m-a--builtin", "r-old": "m-a"}[id]
		if err := se.bs.CreateRun(&bench.Run{ID: id, SuiteID: "s", State: bench.RunCompleted, QueuedAt: 1, StartedAt: 1, FinishedAt: 2}); err != nil {
			t.Fatal(err)
		}
		if err := se.bs.AddStep(&bench.Step{RunID: id, BenchmarkID: "b", Profile: profile, ModelFile: file, State: bench.StepDone, Outcome: bench.OutcomeReady,
			StartedAt: 1, FinishedAt: 2, NodeCount: 1}); err != nil {
			t.Fatal(err)
		}
	}
	id, _ := se.runLoadOnly("m-a")

	groups := jlist(getJSONBody(t, se.env, "/api/bench/aggregates")["by_model_nodes"])
	if len(groups) != 1 || jmap(groups[0])["model_file"] != "file-a.gguf" || jmap(groups[0])["runs"] != 2.0 {
		t.Errorf("by_model_nodes %v", groups)
	}
	rows := jlist(getJSONBody(t, se.env, "/api/bench/results/models")["models"])
	if len(rows) != 1 || jmap(rows[0])["model"] != "file-a.gguf" || jmap(jmap(rows[0])["latest"])["run_id"] != id {
		t.Errorf("results/models %v", rows)
	}
	listed := map[string]bool{}
	for _, r := range jlist(getJSONBody(t, se.env, "/api/bench/runs?model=file-a.gguf")["runs"]) {
		listed[jstr(jmap(r)["id"])] = true
	}
	if !listed[id] || !listed["r-builtin"] || listed["r-old"] {
		t.Errorf("the panel's runs %v, want %s and r-builtin", listed, id)
	}
	if step := jmap(jlist(getJSONBody(t, se.env, "/api/bench/runs/r-old")["steps"])[0]); jstr(step["model_file"]) != "" {
		t.Errorf("the old step was rewritten: %v", step["model_file"])
	}
}

// A run-scoped instance of a script profile of two files is still listed
// under both when its status names the main one.
func TestModelCatalogScopedScriptInstanceNamesItsFile(t *testing.T) {
	in := catalogFixture()
	in.Profiles = append(in.Profiles, map[string]any{"id": "s", "kind": "script", "model": "", "plan": map[string]any{"would_start": true}})
	in.ScriptFiles = map[string][]string{"s": {"gemma.gguf", "unused-3b-Q4_K_M.gguf"}}
	in.Status["instances"] = []any{map[string]any{"profile": "s@e2", "scope": "e2", "production": "s", "state": "ready", "model_file": "gemma.gguf",
		"nodes": []any{map[string]any{"id": "aa:01"}}}}
	for _, m := range BuildModelCatalog(in, "") {
		if k := m["key"]; (k == "gemma.gguf" || k == "unused-3b-Q4_K_M.gguf") && len(jlist(m["instances"])) != 1 {
			t.Errorf("%v: instances %v", k, m["instances"])
		}
	}
}
