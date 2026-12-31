package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The answers for stored built-in profiles, which this version does not run
// (config.Unsupported). Each changed answer has a test of its own.

const answerScript = `def plan(req, fleet):\n    fail(\"no machine\")\n`

// removedEnv is an API whose stored configuration, written by an older
// version, has the built-in profiles old-a (alias old-name) and old-b, a
// script profile and a command profile; the benchmark on-old names old-a,
// and a recipe is stored. From here on the test runs as the shipped program.
func removedEnv(t *testing.T) *env {
	t.Helper()
	e := benchCfgEnv(t)
	must := func(method, path, body string, want int) {
		t.Helper()
		if st, m := e.cdo(method, path, body, map[string]string{"X-Comment": "x"}); st != want {
			t.Fatalf("%s %s: %d %v", method, path, st, m)
		}
	}
	must("PUT", "/api/config/fleet", `{"url":"http://127.0.0.1:1","local_node":"host-1"}`, 200)
	must("PUT", "/api/config/tiers", `[{"match":{"local":true},"priority":1,"headroom_mib":256}]`, 200)
	must("POST", "/api/config/profiles", `{"id":"old-a","model":"a.gguf","ctx":4096,"needs_mib":1000,"aliases":["old-name"],"description":"an old one"}`, 201)
	must("POST", "/api/config/profiles", `{"id":"old-b","kind":"llama","model":"b.gguf","ctx":4096,"needs_mib":1000}`, 201)
	must("POST", "/api/config/profiles", `{"id":"s","kind":"script","script":"`+answerScript+`"}`, 201)
	must("POST", "/api/config/profiles", `{"id":"c","kind":"command","cmd":"serve ${PORT}","needs_mib":100}`, 201)
	must("POST", "/api/bench/benchmarks", `{"id":"on-old","name":"On old","profile":"old-a","requests":[{"prompt":"hi","max_tokens":4}]}`, 201)
	must("POST", "/api/bench/benchmarks", `{"id":"recipe","name":"Recipe","inputs":{"ctx":4096,"model":"a.gguf"},"phases":[{"type":"load"},{"type":"unload"}]}`, 201)
	was := config.BuiltinForTests(false)
	t.Cleanup(func() { config.BuiltinForTests(was) })
	must("PATCH", "/api/config/settings", `{"ttl":"20m"}`, 200) // any write: the configuration is built again
	if n := len(e.sched.Config().Unsupported); n != 2 {
		t.Fatalf("%d unsupported profiles", n)
	}
	return e
}

func removedText(id string) string { return config.UnsupportedText(id, core.KindLlama) }

// Changed answer 1: writes and imports of a built-in profile, and of one
// without a kind, are refused with 400 and one message per profile.
func TestAnswer1_WritesOfBuiltinProfilesAreRefused(t *testing.T) {
	e := removedEnv(t)
	refused := func(method, path, body string, ids ...string) {
		t.Helper()
		st, m := e.cdo(method, path, body, nil)
		er, _ := m["error"].(map[string]any)
		if st != 400 || er == nil {
			t.Fatalf("%s %s: %d %v", method, path, st, m)
		}
		raw := string(rawJSON(m))
		if !strings.Contains(raw, "invalid_config") {
			t.Errorf("%s %s: %s", method, path, raw)
		}
		var msgs []any
		if l, ok := m["messages"].([]any); ok {
			msgs = l
		} else {
			msgs, _ = er["messages"].([]any)
		}
		if len(msgs) != len(ids) {
			t.Fatalf("%s %s: messages %v", method, path, msgs)
		}
		for i, id := range ids {
			if msgs[i] != removedText(id) {
				t.Errorf("%s %s: message %v, want %q", method, path, msgs[i], removedText(id))
			}
		}
	}
	refused("POST", "/api/config/profiles", `{"id":"n","kind":"llama","model":"a.gguf","ctx":4096}`, "n")
	refused("POST", "/api/config/profiles", `{"id":"n","model":"a.gguf","ctx":4096}`, "n")
	refused("PUT", "/api/config/profiles/old-a", `{"model":"a.gguf","ctx":8192}`, "old-a")
	refused("POST", "/api/config/profiles/old-a/promote", `{"comment":"x"}`, "old-a")
	refused("POST", "/api/config/profiles/old-a/demote", `{"comment":"x"}`, "old-a")
	_, doc := e.cdo("GET", "/api/config/export", "", nil)
	keep, _ := json.Marshal(doc)
	if st, m := e.cdo("POST", "/api/config/import?replace=true", string(keep), nil); st != 200 {
		t.Fatalf("import of its own export: %d %v", st, m)
	}
	doc["profiles"].(map[string]any)["n1"] = map[string]any{"model": "a.gguf", "ctx": 4096}
	doc["profiles"].(map[string]any)["n2"] = map[string]any{"kind": "llama", "model": "a.gguf", "ctx": 4096}
	more, _ := json.Marshal(doc)
	refused("POST", "/api/config/import?replace=true", string(more), "n1", "n2")
	if st, m := e.cdo("DELETE", "/api/config/profiles/old-b", "", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, m)
	}
}

// Changed answer 2: the schema says kind is required, script or command,
// with no default.
func TestAnswer2_SchemaRequiresTheKind(t *testing.T) {
	e := removedEnv(t)
	_, m := e.cdo("GET", "/api/config/schema", "", nil)
	seen := map[string]map[string]any{}
	for _, f := range m["fields"].([]any) {
		if f := f.(map[string]any); f["scope"] == "profile" {
			seen[f["key"].(string)] = f
		}
	}
	k := seen["kind"]
	if fmt.Sprint(k["enum"]) != "[script command]" || k["required"] != true || k["default"] != nil {
		t.Fatalf("kind: %v", k)
	}
	if seen["model"] == nil || seen["force_nodes"] == nil || seen["script"] == nil {
		t.Fatalf("fields: %v", seen)
	}
}

// Changed answer 3: a stored one is unknown to every use, with the reason;
// it is gone from /v1/models and still listed by /api/profiles, whose plan
// says why; the configuration and the export hold it as before.
func TestAnswer3_StoredBuiltinProfilesCannotBeUsed(t *testing.T) {
	e := removedEnv(t)
	for _, name := range []string{"old-a", "old-name"} {
		for _, c := range [][3]string{
			{"POST", "/v1/chat/completions", `{"model":"` + name + `","messages":[]}`},
			{"POST", "/api/load", `{"model":"` + name + `"}`},
			{"POST", "/api/plan", `{"model":"` + name + `"}`},
			{"POST", "/api/projection", `{"model":"` + name + `"}`},
			{"POST", "/api/unload", `{"model":"` + name + `"}`},
			{"POST", "/api/cache/evict", `{"model":"` + name + `"}`},
			{"GET", "/upstream/" + name + "/health", ""},
		} {
			req, _ := http.NewRequest(c[0], e.front.URL+c[1], strings.NewReader(c[2]))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b := body(t, resp)
			er, _ := jsonOf(t, b)["error"].(map[string]any)
			if resp.StatusCode != 404 || er["code"] != "model_not_found" && er["reason"] != "model_not_found" ||
				!strings.Contains(fmt.Sprint(er["message"]), removedText("old-a")) {
				t.Errorf("%s %s: %d %s", c[0], c[1], resp.StatusCode, b)
			}
			if resp.Header.Get("Retry-After") != "" {
				t.Errorf("%s %s asks for a retry", c[0], c[1])
			}
		}
	}

	_, m := e.cdo("GET", "/v1/models", "", nil)
	var ids []string
	for _, x := range m["data"].([]any) {
		ids = append(ids, x.(map[string]any)["id"].(string))
	}
	if raw := strings.Join(ids, " "); strings.Contains(raw, "old-") || !slices.Contains(ids, "s") {
		t.Errorf("/v1/models: %v", ids)
	}

	_, m = e.cdo("GET", "/api/profiles", "", nil)
	ids = nil
	for _, x := range m["profiles"].([]any) {
		p := x.(map[string]any)
		id := p["id"].(string)
		ids = append(ids, id)
		if !strings.HasPrefix(id, "old-") {
			continue
		}
		plan := p["plan"].(map[string]any)
		if p["kind"] != "llama" || plan["action"] != "reject" || plan["would_start"] != false || plan["reason"] != removedText(id) {
			t.Errorf("entry %s: %v", id, p)
		}
		if id == "old-a" && (p["model"] != "a.gguf" || p["description"] != "an old one" || fmt.Sprint(p["aliases"]) != "[old-name]" || p["stage"] == nil) {
			t.Errorf("entry %s: %v", id, p)
		}
	}
	if fmt.Sprint(ids) != "[c old-a old-b s]" {
		t.Errorf("/api/profiles: %v", ids)
	}
	for _, path := range []string{"/api/config", "/api/config/export"} {
		_, m := e.cdo("GET", path, "", nil)
		if p, _ := m["profiles"].(map[string]any)["old-a"].(map[string]any); p["model"] != "a.gguf" || p["ctx"] != 4096.0 {
			t.Errorf("%s: %v", path, p)
		}
	}
}

// ignoredLines are the log's lines on ignored fields; a value of a request
// ("secret") must be in no line.
func ignoredLines(t *testing.T, e *env) []string {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(e.logs.String(), "\n") {
		if strings.Contains(l, "were ignored") {
			lines = append(lines, l)
		}
		if strings.Contains(l, "secret") {
			t.Errorf("the log has a value: %s", l)
		}
	}
	return lines
}

// Changed answer 4, first half: a load or a plan that says where to load is
// served as if it did not; the log names the fields and no value.
func TestAnswer4_PlacementFieldsAreIgnored(t *testing.T) {
	e := removedEnv(t)
	cases := map[string]string{ // the fields sent: the names the log has
		`"nodes":["secret-zone"]`: "nodes", `"scope":"secret-scope"`: "scope", `"ctx":2048`: "ctx",
		`"nodes":["secret-zone"],"scope":"secret-scope","ctx":2048`: "nodes scope ctx",
		`"Nodes":"secret-zone","scope":7,"ctx":"secret"`:            "nodes scope ctx",
		`"nodes":["secret-zone"],"parallel":null,"scope":null`:      "nodes",
	}
	sent := func(path, req, names string, do func()) {
		t.Helper()
		before := len(ignoredLines(t, e))
		do()
		lines := ignoredLines(t, e)[before:]
		quoted := "fields=" + names
		if strings.Contains(names, " ") {
			quoted = fmt.Sprintf("fields=%q", names)
		}
		if len(lines) != 1 || !strings.Contains(lines[0], "level=INFO") || !strings.HasSuffix(lines[0], quoted) || !strings.Contains(lines[0], "path="+path+" ") {
			t.Errorf("%s %s: log %q", path, req, lines)
		}
	}
	for _, id := range []string{"s", "c", "old-a", "nobody"} {
		wantSt, want := e.cdo("POST", "/api/plan", `{"model":"`+id+`"}`, nil)
		for fields, names := range cases {
			req := `{"model":"` + id + `",` + fields + `}`
			sent("/api/plan", req, names, func() {
				if st, m := e.cdo("POST", "/api/plan", req, nil); st != wantSt || string(rawJSON(m)) != string(rawJSON(want)) {
					t.Errorf("plan %s: %d %v, want %d %v", req, st, m, wantSt, want)
				}
			})
		}
	}
	req := `{"model":"c","nodes":["secret-zone"],"scope":"secret-scope","ctx":2048}`
	sent("/api/load", req, "nodes scope ctx", func() {
		if st, m := e.cdo("POST", "/api/load", req, nil); st != 202 || m["model"] != "c" || m["msg"] != "loading" || len(m) != 2 {
			t.Errorf("load: %d %v", st, m)
		}
	})
	before := len(ignoredLines(t, e))
	if e.cdo("POST", "/api/plan", `{"model":"s"}`, nil); len(ignoredLines(t, e)) != before {
		t.Error("a plain plan wrote the line")
	}
}

// Changed answer 4, second half: a load or a plan that says how the model
// behaves is refused as before, and the answer names the field and what
// decides it. Nothing loads.
func TestAnswer4_BehaviourFieldsAreRefused(t *testing.T) {
	e := removedEnv(t)
	for id, kind := range map[string]string{"s": "script", "c": "command"} {
		for fields, names := range map[string]string{`"parallel":2`: "parallel", `"kv_quant":"secret"`: "kv_quant", `"flash_attn":true`: "flash_attn",
			`"host":"secret"`: "host", `"thinking":false`: "thinking", `"parallel":"secret","thinking":true,"nodes":["secret-zone"],"scope":"x"`: "parallel, thinking"} {
			for _, path := range []string{"/api/load", "/api/plan"} {
				req := `{"model":"` + id + `",` + fields + `}`
				st, m := e.cdo("POST", path, req, nil)
				want := names + " cannot be set for one load of profile " + id + ": the profile's " + kind + " decides it"
				if er := errOf(m); st != 400 || er["reason"] != "invalid scoped load" || !strings.HasSuffix(fmt.Sprint(er["message"]), want) {
					t.Errorf("%s %s: %d %v, want %q", path, req, st, m, want)
				}
			}
		}
	}
	if l := ignoredLines(t, e); len(l) != 0 {
		t.Errorf("a refused request wrote %q", l)
	}
	if got := e.sched.Running(); len(got) != 0 {
		t.Fatalf("running: %v", got)
	}
	// for a profile this version does not run, that is the answer
	if st, m := e.cdo("POST", "/api/load", `{"model":"old-a","parallel":2}`, nil); st != 404 || !strings.Contains(fmt.Sprint(m), "It is kept as stored") {
		t.Errorf("old-a: %d %v", st, m)
	}
}

// Changed answer 5, first half: the standard set has no rows and says why;
// writing it is refused and writes nothing.
func TestAnswer5_StandardSetIsGone(t *testing.T) {
	e, svc, _ := ssEnv(t)
	was := config.BuiltinForTests(false)
	t.Cleanup(func() { config.BuiltinForTests(was) })
	for _, q := range []string{"", "?short=mine"} {
		st, m := e.cdo("GET", "/api/models/gemma-3-12b-Q4_K_M.gguf/standard-set"+q, "", nil)
		if st != 200 || len(m["rows"].([]any)) != 0 || len(m["to_write"].([]any)) != 0 || m["short_problem"] != config.BuiltinRemoved {
			t.Fatalf("GET %s: %d %v", q, st, m)
		}
	}
	rev := svc.Revision()
	st, m := e.cdo("POST", "/api/models/gemma-3-12b-Q4_K_M.gguf/standard-set", `{"comment":"x"}`, nil)
	if st != 400 || !strings.Contains(fmt.Sprint(m), config.BuiltinRemoved) || svc.Revision() != rev {
		t.Fatalf("POST: %d %v", st, m)
	}
}

// Changed answer 5, second half: a benchmark of a stored built-in profile
// and a recipe, alone or in a group, are refused at the start.
func TestAnswer5_BenchmarksOfBuiltinProfilesDoNotStart(t *testing.T) {
	e := removedEnv(t)
	if st, m := e.cdo("POST", "/api/bench/groups", `{"id":"g","name":"G","benchmarks":["recipe"],"cooldown_s":0,"comment":"x"}`, nil); st != 201 {
		t.Fatalf("group: %d %v", st, m)
	}
	for path, want := range map[string]string{
		"/api/bench/benchmarks/on-old/run": "On old uses the " + removedText("old-a"),
		"/api/bench/benchmarks/recipe/run": "is a recipe, which makes its own profile: " + config.BuiltinRemoved,
		"/api/bench/groups/g/run":          "is a recipe, which makes its own profile: " + config.BuiltinRemoved,
	} {
		st, m := e.cdo("POST", path+"?dry_run=1", `{}`, nil)
		if st != 200 || m["startable"] != false || refusalCodes(m)[0] != "profile_gone" || !strings.Contains(fmt.Sprint(m["refusals"]), want) {
			t.Errorf("dry run %s: %d %v", path, st, m)
		}
		st, m = e.cdo("POST", path, `{"comment":"x"}`, nil)
		if st != 409 && st != 422 || errOf(m)["reason"] != "profile_gone" || !strings.Contains(fmt.Sprint(errOf(m)["message"]), want) {
			t.Errorf("%s: %d %v", path, st, m)
		}
	}
	if n := e.runCount(); n != 0 {
		t.Fatalf("%d runs", n)
	}
}

// The check of an unsaved profile judges it alone: the stored built-in
// profiles beside it are no reason to refuse it, one written anew is,
// and so is a stored one that is changed. A stored one sent back as it is
// (get_profile, then check_profile) is told that it is kept and cannot run.
func TestCheckProfileBesideStoredBuiltinProfiles(t *testing.T) {
	const route = "/api/config/check-profile"
	e := removedEnv(t)
	st, m := e.cdo("POST", route, `{"id":"new","profile":{"kind":"script","script":"`+answerScript+`"}}`, nil)
	if msgs, ok := m["messages"].([]any); st != 200 || !ok || len(msgs) != 0 || m["plan"] == nil {
		t.Errorf("a script profile: %d %v", st, m)
	}
	st, m = e.cdo("POST", route, `{"id":"new","profile":{"model":"a.gguf","ctx":4096}}`, nil)
	if msgs, ok := m["messages"].([]any); st != 200 || !ok || len(msgs) != 1 || msgs[0] != removedText("new") {
		t.Errorf("a built-in profile: %d %v", st, m)
	}
	for _, id := range []string{"old-a", "old-b"} { // without a kind, and kind llama
		st, m = e.cdo("GET", "/api/config/profiles/"+id, "", nil)
		stored, ok := m["profile"].(map[string]any)
		if st != 200 || !ok {
			t.Fatalf("%s: %d %v", id, st, m)
		}
		for _, c := range []struct{ what, description string }{{"unchanged", ""}, {"changed", "another text"}} {
			if c.description != "" {
				stored["description"] = c.description
			}
			st, m = e.cdo("POST", route, string(rawJSON(map[string]any{"id": id, "profile": stored})), nil)
			if msgs, ok := m["messages"].([]any); st != 200 || !ok || len(msgs) != 1 || msgs[0] != removedText(id) || m["plan"] != nil {
				t.Errorf("%s %s: %d %v", id, c.what, st, m)
			}
		}
	}
}

// Every route is asked once with the id of a stored built-in profile where
// it takes a name: none fails inside, nothing is loaded or started, and the
// stored profiles are as they were.
func TestEveryRouteWithAStoredBuiltinProfile(t *testing.T) {
	e := removedEnv(t)
	before := string(rawJSON(e.sched.Config().Unsupported["old-a"]))
	hole := regexp.MustCompile(`\{[^}]*\}`)
	skip := map[string]bool{
		"GET /ws": true, "GET /api/events": true, "/": true, // streams, the catch-all
		"DELETE /api/config/profiles/{id...}": true, // it works: TestAnswer1
		"DELETE /api/models/{key...}":         true, "POST /api/config/import": true,
		"POST /api/config/revisions/{n}/rollback": true,
	}
	asked := 0
	for pattern := range routeScopes {
		if skip[pattern] {
			continue
		}
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			method, path = "POST", pattern
		}
		path = hole.ReplaceAllStringFunc(path, func(h string) string {
			if h == "{$}" {
				return ""
			}
			return "old-a"
		})
		req, err := http.NewRequest(method, e.front.URL+path, strings.NewReader(`{"model":"old-a","profile":"old-a","comment":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		if method == "GET" {
			req.Body, req.ContentLength = nil, 0
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", pattern, err)
		}
		b := body(t, resp)
		asked++
		if resp.StatusCode == 500 || resp.StatusCode == 502 {
			t.Errorf("%s: %d %s", pattern, resp.StatusCode, b)
		}
	}
	if asked < 100 {
		t.Fatalf("asked %d routes", asked)
	}
	if got := e.sched.Running(); len(got) != 0 {
		t.Fatalf("running: %v", got)
	}
	if p := e.sched.Config().Unsupported["old-a"]; p == nil || string(rawJSON(p)) != before {
		t.Fatalf("old-a is %v", p)
	}
}
