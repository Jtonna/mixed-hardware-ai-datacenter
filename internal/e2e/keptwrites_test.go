package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// keptTexts are profiles of a kind this version does not run, as an older
// version stored them.
var keptTexts = map[string]string{
	"old-a": `{"model":"a.gguf","ctx":4096,"needs_mib":500,"aliases":["old-name"]}`,
	"old-b": `{"kind":"llama","model":"b.gguf","ctx":4096,"aliases":["old-b-name"],"stage":"production","display_name":"Old B"}`,
	"old-c": `{"model":"a.gguf","ctx":8192}`,
}

// keptEnv is one row's scheduler on its own copy of the prepared database.
type keptEnv struct {
	*cluster
	t       *testing.T
	o       options
	data    string
	models  string
	rev     int64  // the revision the row starts from
	trashID string // of the last deleteA
}

func (e *keptEnv) start() {
	e.t.Helper()
	e.cluster = startCluster(e.t, e.o) // fails when /health is not 200
}

// want sends a request and wants the status; it returns the answer.
func (e *keptEnv) want(status int, method, path, body string) string {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Comment", "x")
	req.Header.Set("X-Source", "ui") // the model trash is the UI's
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	if resp.StatusCode != status {
		e.t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, status, b.String())
	}
	return b.String()
}

// scriptProfile is the body of a script profile, with its id when it has one.
func scriptProfile(id, alias string) string {
	m := map[string]any{"kind": "script", "aliases": []string{alias}, "script": "def plan(req, fleet):\n    fail(\"no\")\n"}
	if id != "" {
		m["id"] = id
	}
	return canonJSON(m)
}

func canonJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// create adds the script profile n with the alias.
func (e *keptEnv) create(status int, alias string) {
	e.t.Helper()
	e.want(status, "POST", "/api/config/profiles", scriptProfile("n", alias))
}

// deleteA moves a.gguf to the trash, and old-a and old-c with it.
func (e *keptEnv) deleteA() {
	e.t.Helper()
	var m struct {
		TrashID string   `json:"trash_id"`
		Removed []string `json:"profiles_removed"`
	}
	if err := json.Unmarshal([]byte(e.want(200, "POST", "/api/models/delete/a.gguf", `{"comment":"x"}`)), &m); err != nil || len(m.Removed) != 2 {
		e.t.Fatalf("delete: %v %+v", err, m)
	}
	e.trashID = m.TrashID
}

func (e *keptEnv) restore(status int, options string) string {
	e.t.Helper()
	return e.want(status, "POST", "/api/models/trash/"+e.trashID+"/restore", `{"comment":"x"`+options+`}`)
}

// imports sends the scheduler's own export back, changed.
func (e *keptEnv) imports(status int, change func(profiles map[string]any)) {
	e.t.Helper()
	d := e.jsonGet("/api/config/export")
	change(d["profiles"].(map[string]any))
	e.want(status, "POST", "/api/config/import?replace=true", canonJSON(d))
}

// cli runs import-config --replace on a YAML file while no scheduler runs.
func (e *keptEnv) cli(ok bool, change func(yaml string) string) {
	e.t.Helper()
	stopCluster(e.t, e.cluster)
	file := filepath.Join(e.t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(change(keptYAML)), 0o644); err != nil {
		e.t.Fatal(err)
	}
	out, err := exec.Command(schedBin, "import-config", "--replace", "--data-dir", e.data, "--models-dir", e.models, file).CombinedOutput()
	if (err == nil) != ok {
		e.t.Fatalf("import-config: %v, want ok %v\n%s", err, ok, out)
	}
	e.start()
}

// killed leaves the trash item as a kill in that state does (the file in the
// models folder, its profiles not in the configuration), and starts again.
func (e *keptEnv) killed(state string) {
	e.t.Helper()
	stopCluster(e.t, e.cluster)
	if err := os.Rename(filepath.Join(e.models, ".trash", e.trashID, "a.gguf"), filepath.Join(e.models, "a.gguf")); err != nil {
		e.t.Fatal(err)
	}
	withConfigStore(e.t, e.data, func(st *cfgstore.Store) {
		if err := st.TrashSetState(e.trashID, state, 0, nil, "", 1); err != nil {
			e.t.Fatal(err)
		}
	})
	e.start()
}

func withConfigStore(t *testing.T, data string, f func(*cfgstore.Store)) {
	t.Helper()
	db, err := bench.OpenStore(data)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cs, err := cfgstore.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	f(cs)
}

// keptYAML names the kept profiles in another order and spelling than stored.
const keptYAML = `fleet: {local_node: host-1}
defaults: {membership: fleet}
tiers:
  - {match: {local: true}, priority: 1, headroom_mib: 256}
profiles:
  s: {kind: script, aliases: [s-name], script: "def plan(req, fleet):\n    fail(\"no\")\n"}
  old-a: {ctx: 4096, needs_mib: 500, model: a.gguf, aliases: [old-name]}
  old-b: {kind: llama, model: b.gguf, ctx: 4096, aliases: [old-b-name], display_name: Old B, stage: production}
  old-c: {ctx: 8192, model: a.gguf}
`

// keptWrites is every way the configuration is written: each path of the
// program that reaches cfgsvc's commit, on a store that holds kept profiles.
// A new path gets a row. gone are the kept profiles the row leaves out, added
// the new ids it leaves one under.
var keptWrites = []struct {
	name  string
	do    func(e *keptEnv)
	gone  []string
	added map[string]string
}{
	{name: "create a profile", do: func(e *keptEnv) { e.create(201, "n-name") }},
	{name: "create one with a kept profile's alias", do: func(e *keptEnv) { e.create(400, "old-name") }},
	{name: "create one with a kept profile's id as alias", do: func(e *keptEnv) { e.create(400, "old-a") }},
	{name: "create one of a kind that does not run", do: func(e *keptEnv) {
		e.want(400, "POST", "/api/config/profiles", `{"id":"n","model":"a.gguf","ctx":4096}`)
	}},
	{name: "update a kept profile with the same fields", do: func(e *keptEnv) {
		e.want(200, "PUT", "/api/config/profiles/old-a", `{"aliases":["old-name"],"needs_mib":500,"ctx":4096,"model":"a.gguf"}`)
	}},
	{name: "update a kept profile, stage and display name left out", do: func(e *keptEnv) {
		e.want(400, "PUT", "/api/config/profiles/old-b", `{"kind":"llama","model":"b.gguf","ctx":4096,"aliases":["old-b-name"]}`)
	}},
	{name: "update a kept profile to lose its alias", do: func(e *keptEnv) {
		e.want(400, "PUT", "/api/config/profiles/old-a", `{"model":"a.gguf","ctx":4096,"needs_mib":500}`)
	}},
	{name: "replace a kept profile by a script with its alias", gone: []string{"old-a"}, do: func(e *keptEnv) {
		e.want(200, "PUT", "/api/config/profiles/old-a", scriptProfile("", "old-name"))
	}},
	{name: "update a script to take a kept profile's alias", do: func(e *keptEnv) {
		e.want(400, "PUT", "/api/config/profiles/s", scriptProfile("", "old-name"))
	}},
	{name: "promote and demote a kept profile", do: func(e *keptEnv) {
		e.want(400, "POST", "/api/config/profiles/old-a/promote", `{"comment":"x"}`)
		e.want(400, "POST", "/api/config/profiles/old-b/demote", `{"comment":"x"}`)
	}},
	{name: "delete a kept profile, a script takes its alias", gone: []string{"old-a"}, do: func(e *keptEnv) {
		e.want(200, "DELETE", "/api/config/profiles/old-a", "")
		e.create(201, "old-name")
	}},
	{name: "roll back while a script has a kept profile's alias", do: func(e *keptEnv) {
		e.want(200, "DELETE", "/api/config/profiles/old-a", "")
		e.create(201, "old-name")
		e.want(200, "POST", fmt.Sprintf("/api/config/revisions/%d/rollback", e.rev), "{}")
	}},
	{name: "import its own export (JSON)", do: func(e *keptEnv) { e.imports(200, func(map[string]any) {}) }},
	{name: "import, an alias moved from a kept profile to a script (JSON)", do: func(e *keptEnv) {
		e.imports(400, func(ps map[string]any) {
			delete(ps["old-a"].(map[string]any), "aliases")
			ps["s"].(map[string]any)["aliases"] = []string{"old-name"}
		})
	}},
	{name: "import, a script with a kept profile's alias (JSON)", do: func(e *keptEnv) {
		e.imports(400, func(ps map[string]any) { ps["s"].(map[string]any)["aliases"] = []string{"old-name"} })
	}},
	{name: "import, a kept profile under another id (JSON)", do: func(e *keptEnv) {
		e.imports(400, func(ps map[string]any) {
			ps["renamed"] = ps["old-a"]
			delete(ps, "old-a")
		})
	}},
	{name: "import-config (YAML)", do: func(e *keptEnv) { e.cli(true, func(y string) string { return y }) }},
	{name: "import-config, a script with a kept profile's alias (YAML)", do: func(e *keptEnv) {
		e.cli(false, func(y string) string { return strings.Replace(y, "[s-name]", "[old-name]", 1) })
	}},
	{name: "import-config, an alias moved from a kept profile to a script (YAML)", do: func(e *keptEnv) {
		e.cli(false, func(y string) string {
			return strings.Replace(strings.Replace(y, ", aliases: [old-name]", "", 1), "[s-name]", "[old-name]", 1)
		})
	}},
	{name: "settings, recovery, fleet, tiers and the node lists", do: func(e *keptEnv) {
		e.want(200, "PATCH", "/api/config/settings", `{"ttl":"20m"}`)
		e.want(200, "PATCH", "/api/config/recovery", `{}`)
		e.want(200, "PUT", "/api/config/recovery", `{}`)
		e.want(200, "PATCH", "/api/config/fleet", `{"stale_after":"50s"}`)
		e.want(200, "PUT", "/api/config/fleet", `{"local_node":"host-1"}`)
		e.want(200, "PUT", "/api/config/tiers", `[{"match":{"local":true},"priority":1,"headroom_mib":300}]`)
		e.want(200, "PUT", "/api/config/exclude-nodes", `["nobody"]`)
		e.want(200, "PUT", "/api/config/no-auto-nodes", `["nobody"]`)
		e.want(200, "PUT", "/api/config/node-overrides", `{}`)
	}},
	{name: "delete the file", gone: []string{"old-a", "old-c"}, do: func(e *keptEnv) { e.deleteA() }},
	{name: "restore the file", do: func(e *keptEnv) { e.deleteA(); e.restore(200, "") }},
	{name: "restore, the alias is taken", gone: []string{"old-a", "old-c"}, do: func(e *keptEnv) {
		e.deleteA()
		e.create(201, "old-name")
		e.restore(409, "")
	}},
	{name: "restore with rename_taken, the alias is taken", gone: []string{"old-a"}, do: func(e *keptEnv) {
		e.deleteA()
		e.create(201, "old-name")
		if a := e.restore(200, `,"rename_taken":true`); !strings.Contains(a, `"id":"old-a"`) {
			e.t.Fatalf("restore: %s", a)
		}
	}},
	{name: "restore with hold_back_refused, then again once the alias is free", do: func(e *keptEnv) {
		e.deleteA()
		e.create(201, "old-name")
		e.restore(200, `,"hold_back_refused":true`)
		e.want(200, "DELETE", "/api/config/profiles/n", "")
		e.restore(200, "")
	}},
	{name: "restore with rename_taken, the id is taken", gone: []string{"old-a"}, added: map[string]string{"old-a-restored": "old-a"}, do: func(e *keptEnv) {
		e.deleteA()
		e.want(201, "POST", "/api/config/profiles", scriptProfile("old-a", "other"))
		e.restore(200, `,"rename_taken":true`)
	}},
	{name: "a start undoes a delete that was killed", do: func(e *keptEnv) {
		e.deleteA()
		e.killed(cfgstore.TrashPending)
	}},
	{name: "a start undoes a delete that was killed, the alias is taken", gone: []string{"old-a", "old-c"}, do: func(e *keptEnv) {
		e.deleteA()
		e.create(201, "old-name")
		e.killed(cfgstore.TrashPending)
	}},
	{name: "a start completes a restore that was killed", do: func(e *keptEnv) {
		e.deleteA()
		e.killed(cfgstore.TrashRestoring)
	}},
	{name: "a start completes a restore that was killed, the alias is taken", gone: []string{"old-a"}, do: func(e *keptEnv) {
		e.deleteA()
		e.create(201, "old-name")
		e.killed(cfgstore.TrashRestoring)
	}},
}

// After every write path on a store with kept profiles, the scheduler, run as
// a process with its real start, starts on the row that is stored, serves,
// has each kept profile as it was, and takes an ordinary write. A row it
// cannot read is a full outage that no older version ends. With
// POTLUCK_OLDER_SCHEDULER set (scripts/scheduler-db-older-check.sh) the older
// scheduler starts on each row too.
func TestEveryConfigurationWriteLeavesARowThatStarts(t *testing.T) {
	// one database for all rows: imported, then the kept profiles written into
	// it as an older version left them
	seed, yaml := filepath.Join(t.TempDir(), "data"), filepath.Join(t.TempDir(), "seed.yaml")
	if err := os.WriteFile(yaml, []byte(keptYAML[:strings.Index(keptYAML, "  old-a:")]), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(schedBin, "import-config", "--data-dir", seed, "--models-dir", t.TempDir(), yaml).CombinedOutput(); err != nil {
		t.Fatalf("import-config: %v\n%s", err, out)
	}
	var rev int64
	withConfigStore(t, seed, func(cs *cfgstore.Store) {
		r, err := cs.Latest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for id, text := range keptTexts {
			p := &config.ProfileSpec{}
			if err := json.Unmarshal([]byte(text), p); err != nil || !p.Kept() {
				t.Fatalf("%s: %v", id, err)
			}
			r.Doc.Profiles[id] = p
		}
		if rev, _, err = cs.Commit(context.Background(), cfgstore.Change{Doc: r.Doc}); err != nil {
			t.Fatal(err)
		}
	})
	for _, row := range keptWrites {
		t.Run(row.name, func(t *testing.T) {
			e := &keptEnv{t: t, rev: rev, data: filepath.Join(t.TempDir(), "data"), models: t.TempDir()}
			if err := os.CopyFS(e.data, os.DirFS(seed)); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"a.gguf", "b.gguf"} {
				if err := os.WriteFile(filepath.Join(e.models, f), []byte("GGUF"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			e.o = options{keepConfig: true, topLevel: "data_dir: \"" + filepath.ToSlash(e.data) + "\"\n", args: []string{"--models-dir", e.models}}
			e.start()
			row.do(e)
			stopCluster(t, e.cluster)

			e.start()
			e.want(200, "GET", "/api/status", "")
			want := map[string]string{}
			for id, text := range keptTexts {
				want[id] = text
			}
			for _, id := range row.gone {
				delete(want, id)
			}
			for id, from := range row.added {
				want[id] = keptTexts[from]
			}
			withRow := e.jsonGet("/api/config/export")["profiles"].(map[string]any)
			for id, text := range want {
				var w any
				json.Unmarshal([]byte(text), &w)
				if got := canonJSON(withRow[id]); got != canonJSON(w) {
					t.Errorf("%s is %s, want %s", id, got, text)
				}
			}
			for id, p := range withRow {
				if k, _ := p.(map[string]any)["kind"].(string); (k == "" || k == "llama") && want[id] == "" {
					t.Errorf("a kept profile %s: %v", id, p)
				}
			}
			e.want(200, "PATCH", "/api/config/settings", `{"queue_timeout":"71s"}`)
			if older := os.Getenv("POTLUCK_OLDER_SCHEDULER"); older != "" {
				stopCluster(t, e.cluster)
				saved := schedBin
				defer func() { schedBin = saved }()
				schedBin = older
				e.start()
				e.want(200, "GET", "/api/status", "")
			}
		})
	}
}
