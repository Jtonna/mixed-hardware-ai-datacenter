package api

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// withTools adds build t1 of engine toy, which has the tool facts.
func (se *scriptDelEnv) withTools() {
	se.t.Helper()
	src := filepath.Join(se.t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "t1", Platforms: map[string]map[string][]byte{"linux-x86_64-cuda": {"server": []byte("x")}},
		Tools: map[string]map[string][]byte{scheduler.DefaultToolsPlatform(): {"facts": []byte("#!/bin/sh\necho '{}'\n")}}}); err != nil {
		se.t.Fatal(err)
	}
	if _, err := se.engines.Import(src); err != nil {
		se.t.Fatal(err)
	}
}

func (se *scriptDelEnv) check(id string, profile map[string]any) map[string]any {
	se.t.Helper()
	st, m := se.cdo("POST", "/api/config/check-profile", engToJSON(map[string]any{"id": id, "profile": profile}), nil)
	if st != 200 {
		se.t.Fatalf("check %s: %d %v", id, st, m)
	}
	return m
}

// stored is everything the database holds, the configuration document, its
// revision and what the scheduler shows as history, as one text.
func (se *scriptDelEnv) stored() string {
	se.t.Helper()
	var b strings.Builder
	fmt.Fprintln(&b, se.svc.Revision(), engToJSON(se.svc.Document()))
	rows, err := se.bs.DB().Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		se.t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	if len(tables) < 5 {
		se.t.Fatalf("tables %v", tables)
	}
	for _, n := range tables {
		rs, err := se.bs.DB().Query(`SELECT * FROM "` + n + `"`)
		if err != nil {
			se.t.Fatal(err)
		}
		cols, _ := rs.Columns()
		for rs.Next() {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rs.Scan(ptrs...)
			fmt.Fprintf(&b, "%s %q\n", n, vals)
		}
		rs.Close()
	}
	for _, p := range []string{"/api/audit?limit=1000", "/api/requests", "/api/history", "/api/measurements"} {
		st, m := se.cdo("GET", p, "", nil)
		fmt.Fprintln(&b, p, st, engToJSON(m["entries"]), engToJSON(m["requests"]), engToJSON(m["events"]), engToJSON(m["rows"]))
	}
	return b.String()
}

func msgs(m map[string]any) string { return engToJSON(m["messages"]) }

func checkedPlan(m map[string]any) map[string]any { p, _ := m["plan"].(map[string]any); return p }

func scriptErrOf(m map[string]any) map[string]any {
	s, _ := checkedPlan(m)["script"].(map[string]any)
	e, _ := s["error"].(map[string]any)
	return e
}

func toySpec(src string, options map[string]any) map[string]any {
	return map[string]any{"kind": "script", "stage": "test", "script": src, "options": options}
}

// The answers of a check: a plan, a script error with its place, what a
// write would refuse.
func TestCheckProfile_Answers(t *testing.T) {
	se := newScriptDelEnv(t)
	se.withTools()
	se.file("w.gguf", "GGUF-weights")
	opts := map[string]any{"weights": "w.gguf"}
	good := toyScriptFor(`engine("toy")`)
	before := se.stored()

	m := se.check("new", toySpec(good, opts))
	if p := checkedPlan(m); msgs(m) != "[]" || p["action"] != "start" || p["model"] != "new" || !strings.Contains(engToJSON(p["script"]), `"n1"`) || m["revision"] != float64(se.svc.Revision()) {
		t.Fatalf("a good script: %v", m)
	}
	// the pin of the unsaved profile counts, not the active build
	pinned := toySpec(good, opts)
	pinned["engines"] = map[string]any{"toy": "b1"}
	if m := se.check("new", pinned); !strings.Contains(engToJSON(checkedPlan(m)["script"]), `"b1"`) {
		t.Fatalf("a pin: %v", m)
	}
	pinned["engines"] = map[string]any{"toy": "gone"}
	if m := se.check("new", pinned); checkedPlan(m)["action"] != "reject" || !strings.Contains(engToJSON(scriptErrOf(m)), "gone") {
		t.Fatalf("a missing build: %v", m)
	}
	// what the script itself refuses, with its line
	if m := se.check("new", toySpec("def plan(req, fleet):\n    x = 1\n    fail(\"no room today\")\n", nil)); msgs(m) != "[]" ||
		scriptErrOf(m)["message"] != "no room today" && !strings.Contains(engToJSON(scriptErrOf(m)), "no room today") || !strings.HasPrefix(fmt.Sprint(scriptErrOf(m)["pos"]), "profile.star:3:") {
		t.Fatalf("fail(): %v", m)
	}
	// a text that does not parse is refused by a write, and has its place too
	if m := se.check("new", toySpec("def plan(req, fleet):\n    return (\n", nil)); !strings.Contains(msgs(m), "script:") || scriptErrOf(m)["kind"] != "syntax" ||
		!strings.HasPrefix(fmt.Sprint(scriptErrOf(m)["pos"]), "profile.star:") {
		t.Fatalf("a syntax error: %v", m)
	}
	// refused fields: messages, no plan
	bad := toySpec(good, opts)
	bad["ctx"] = 4096
	if m := se.check("new", bad); !strings.Contains(msgs(m), "ctx") || m["plan"] != nil {
		t.Fatalf("a refused field: %v", m)
	}
	bad = toySpec(good, opts)
	bad["nosuch"] = 1
	if m := se.check("new", bad); !strings.Contains(msgs(m), "nosuch") || m["plan"] != nil {
		t.Fatalf("an unknown field: %v", m)
	}
	// another kind: what a write would say, no plan
	if m := se.check("new", map[string]any{"model": "w.gguf", "ctx": 2048, "needs_mib": 100}); msgs(m) != "[]" || m["plan"] != nil {
		t.Fatalf("a built-in kind: %v", m)
	}
	for _, body := range []string{``, `[]`, `{"id":"x"}`, `{"profile":{"kind":"script"}}`, `{"id":"x","profile":[]}`, `{"id":"x","profile":{},"force":true}`} {
		if st, m := se.cdo("POST", "/api/config/check-profile", body, nil); st != 400 {
			t.Fatalf("body %q: %d %v", body, st, m)
		}
	}
	if after := se.stored(); after != before {
		t.Fatalf("the checks stored something:\nbefore %s\nafter  %s", before, after)
	}
}

// A script that needs an engine's tool or helpers gets neither: the check
// says so and how to get the answer, starts nothing and stores nothing, and
// a later plan of the saved profile finds nothing it left.
func TestCheckProfile_NoToolNoHelperNothingStored(t *testing.T) {
	se := newScriptDelEnv(t)
	se.withTools()
	const helper = `helpers = [role("n1", e, program = "server", args = ["--port", PORT], needs = None, name = "h")], wait = False`
	for name, call := range map[string]string{
		"a tool":            `probe(e, "facts", ["--x"])`,
		"a background tool": `probe(e, "facts", ["--x"], wait = False)`,
		"helpers":           `probe(e, "facts", ["--rpc", addr("h")], ` + strings.Replace(helper, "needs = None, ", "", 1) + `)`,
	} {
		t.Run(name, func(t *testing.T) {
			src := "def plan(req, fleet):\n    e = engine(\"toy\", build = \"t1\")\n    f = " + call + "\n    if f == None:\n        fail(\"no figures\")\n    fail(\"got \" + str(f))\n"
			before, starts := se.stored(), len(se.gl.specs)
			m := se.check("figs", toySpec(src, nil))
			got := engToJSON(m)
			if msgs(m) != "[]" || !strings.Contains(got, "needs a tool run") || !strings.Contains(got, "save the profile at stage test") || strings.Contains(got, "got {") {
				t.Fatalf("check: %v", m)
			}
			if a := checkedPlan(m)["action"]; a != "reject" && a != "queue" {
				t.Fatalf("action %v", a)
			}
			if after := se.stored(); after != before {
				t.Fatalf("stored:\nbefore %s\nafter  %s", before, after)
			}
			if len(se.gl.specs) != starts || se.instance("figs") != nil {
				t.Fatal("the check started something")
			}
			if st, needs := se.cdo("GET", "/api/needs", "", nil); st != 200 || strings.Contains(engToJSON(needs), "figs") {
				t.Fatalf("needs: %d %v", st, needs)
			}
		})
	}
}

// A profile that is loaded is checked all the same, against its unsaved
// text; its instance, a queued request and the family its requests are
// routed by stay as they were.
func TestCheckProfile_LoadedAndQueuedStayAsTheyWere(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.script("busy", `engine("toy")`, nil)
	se.script("next", `engine("toy")`, nil)
	var wg sync.WaitGroup
	defer wg.Wait()
	release := sync.OnceFunc(func() { close(se.hold) })
	defer release()
	se.load("busy")
	var c1, c2 int
	ask := func(id string, code *int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(se.front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"`+id+`","messages":[{"role":"user","content":"HOLD"}]}`))
			if err == nil {
				resp.Body.Close()
				*code = resp.StatusCode
			}
		}()
	}
	ask("busy", &c1)
	eventually(t, "busy serves", func() bool { in := se.instance("busy"); return in != nil && in.InFlight == 1 })
	ask("next", &c2)
	eventually(t, "next is queued with a plan", func() bool {
		q, err := se.sched.QueuedFiles(context.Background())
		return err == nil && len(q["next"]) == 1
	})
	rev, doc := se.svc.Revision(), engToJSON(se.svc.Document())
	famBusy, famNext := se.sched.Family("busy"), se.sched.Family("next")

	changed := strings.Replace(strings.Replace(toyScriptFor(`engine("toy", build = "b1")`), `api = "chat"`, `api = "images"`, 1), `"--weights"`, `"--changed"`, 1)
	m := se.check("busy", toySpec(changed, map[string]any{"weights": "w.gguf"}))
	if p := checkedPlan(m); p["instance"] != "ready" || p["action"] == "serve" || !strings.Contains(engToJSON(p["script"]), `"b1"`) || !strings.Contains(engToJSON(p["script"]), `"images"`) {
		t.Fatalf("a loaded profile's unsaved script was not run: %v", m)
	}
	se.check("next", toySpec(changed, map[string]any{"weights": "w.gguf"}))
	se.check("next", toySpec("def plan(req, fleet):\n    fail(\"broken\")\n", nil))
	if se.svc.Revision() != rev || engToJSON(se.svc.Document()) != doc {
		t.Fatal("the configuration changed")
	}
	if se.sched.Family("busy") != famBusy || se.sched.Family("next") != famNext {
		t.Fatalf("families %q %q, were %q %q", se.sched.Family("busy"), se.sched.Family("next"), famBusy, famNext)
	}
	if in := se.instance("busy"); in == nil || in.StaleProfile || in.InFlight != 1 {
		t.Fatalf("busy: %+v", in)
	}
	if q, err := se.sched.QueuedFiles(context.Background()); err != nil || len(q["next"]) != 1 {
		t.Fatalf("the queued request lost its plan: %v %v", q, err)
	}
	release()
	eventually(t, "busy is idle and unloaded", func() bool { st, _ := se.cdo("POST", "/api/unload", `{"model":"busy"}`, nil); return st == 200 })
	eventually(t, "next loads as saved", func() bool { in := se.instance("next"); return in != nil && in.State == "ready" })
	se.gl.mu.Lock()
	last := se.gl.specs[len(se.gl.specs)-1]
	se.gl.mu.Unlock()
	if s := engToJSON(last.Spec); strings.Contains(s, "--changed") || !strings.Contains(s, "--weights") {
		t.Fatalf("next was launched from the unsaved text: %s", s)
	}
}

// The save of a checked profile works as before, and the check's revision
// is what If-Match takes.
func TestCheckProfile_ThenSaveWithItsRevision(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.script("p", `engine("toy")`, nil)
	spec := toySpec(toyScriptFor(`engine("toy", build = "b1")`), map[string]any{"weights": "w.gguf", "n": 30, "s": "30", "b": true})
	m := se.check("p", spec)
	rev := fmt.Sprint(m["revision"])
	if st, r := se.cdo("PUT", "/api/config/profiles/p", engToJSON(spec), map[string]string{"If-Match": rev}); st != 200 {
		t.Fatalf("save: %d %v", st, r)
	}
	if st, r := se.cdo("PUT", "/api/config/profiles/p", engToJSON(spec), map[string]string{"If-Match": rev}); st != 409 || errOf(r)["type"] != "stale_revision" {
		t.Fatalf("a second save on the old revision: %d %v", st, r)
	}
	if o := engToJSON(se.svc.Document().Profiles["p"].Options); o != `{"b":true,"n":30,"s":"30","weights":"w.gguf"}` {
		t.Fatalf("options %s", o)
	}
}
