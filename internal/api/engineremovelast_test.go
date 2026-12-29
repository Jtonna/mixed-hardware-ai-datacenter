package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// TestEngineDelete_LastBuild: an engine's only build is its active build and
// no route makes another one active, so DELETE takes it, and the engine,
// once nothing uses the engine. Each use refuses it with a 409 that names
// it: a node holding the set, an instance, a profile pinning another build
// of the engine, a script that names the engine (test profiles too), and a
// built-in engine. The removal is audited with engine_removed.
func TestEngineDelete_LastBuild(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var uses []scheduler.EngineUse
	var holders []string
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return uses, nil }
		o.EngineHolders = func(string, string) []string { return holders }
	})
	for _, eng := range []string{"gamma"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, eng, "v1", "linux-amd64-vulkan", eng)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", eng, st, m)
		}
		if st, m := e.cdo("POST", "/api/engines/"+eng+"/active", `{"build":"v1"}`, nil); st != 200 {
			t.Fatalf("activate %s: %d %v", eng, st, m)
		}
	}
	// refused: a 409 with a reason containing want, Retry-After only when
	// every reason passes by itself, and the build still active
	refused := func(what, want, retryAfter string) []any {
		t.Helper()
		req, _ := http.NewRequest("DELETE", e.front.URL+"/api/engines/gamma/v1", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(body(t, resp)), &m)
		if resp.StatusCode != 409 || !strings.Contains(engToJSON(m["reasons"]), want) {
			t.Fatalf("%s: %d %v, want a reason %q", what, resp.StatusCode, m, want)
		}
		if got := resp.Header.Get("Retry-After"); got != retryAfter {
			t.Fatalf("%s: Retry-After %q, want %q", what, got, retryAfter)
		}
		if _, ok := d.Active("gamma"); !ok {
			t.Fatalf("%s: the refused removal changed the active build", what)
		}
		r, _ := m["reasons"].([]any)
		return r
	}
	holders = []string{"node n1 (holds the set)"}
	refused("a node holds the set", "node n1 (holds the set)", "")
	holders = nil
	uses = []scheduler.EngineUse{{Engine: "gamma", Build: "v1", Profile: "sd-a", What: "instance loaded"}}
	refused("an instance", "profile sd-a (instance loaded)", "")
	uses = []scheduler.EngineUse{{Profile: "sd-b", What: "script running", Unknown: true}}
	refused("a script running", "profile sd-b (its script is running", "5")
	uses = nil

	profile := func(id string, fields map[string]any) {
		t.Helper()
		b, _ := json.Marshal(fields)
		if st, m := e.cdo("POST", "/api/config/profiles", string(b), nil); st != 201 {
			t.Fatalf("create %s: %d %v", id, st, m)
		}
	}
	drop := func(id string) {
		t.Helper()
		if st, m := e.cdo("DELETE", "/api/config/profiles/"+id, "", nil); st != 200 {
			t.Fatalf("delete profile %s: %d %v", id, st, m)
		}
	}
	src := "def plan(req, fleet):\n    fail(\"x\")\n"
	// each message says which profile, its stage, and what to change; a
	// profile refusal does not pass by itself, so no Retry-After, also
	// beside a running script
	profile("pin-other", map[string]any{"id": "pin-other", "kind": "script", "script": src, "engines": map[string]string{"gamma": "v9"}})
	refused("a pin of another build", "profile pin-other (stage production): its engines field pins engine gamma to build v9; remove gamma from its engines field, or delete the profile", "")
	uses = []scheduler.EngineUse{{Profile: "sd-b", What: "script running", Unknown: true}}
	refused("a pin beside a running script", "profile pin-other (stage production)", "")
	uses = nil
	drop("pin-other")
	profile("twin", map[string]any{"id": "twin", "kind": "script", "script": "load(\"@gamma//split.star\", \"x\")\n" + src})
	refused("an unpinned load of the engine", `profile twin (stage production): its script names engine gamma at line 1: load(\"@gamma//split.star\"); change or remove those lines, or delete the profile`, "")
	drop("twin")
	profile("probe", map[string]any{"id": "probe", "kind": "script", "stage": "test", "script": "def plan(req, fleet):\n    e = engine('gamma')\n    b = engine('gamma', build='v1')\n    fail(\"x\")\n"})
	refused("a test profile's engine() calls", `profile probe (stage test): its script names engine gamma at line 2: engine(\"gamma\"), line 3: engine(\"gamma\", build=\"v1\")`, "")
	drop("probe")
	// a pin of this very build is one reason (the scheduler's), not two
	profile("pinself", map[string]any{"id": "pinself", "kind": "script", "script": src, "engines": map[string]string{"gamma": "v1"}})
	uses = []scheduler.EngineUse{{Engine: "gamma", Build: "v1", Profile: "pinself", What: "pinned by its engines field"}}
	if rs := refused("a pin of this build", "profile pinself (pinned by its engines field)", ""); len(rs) != 1 {
		t.Fatalf("a pin of this build: reasons %v, want one", rs)
	}
	uses = nil
	drop("pinself")
	// not a mention of gamma: another engine with the same prefix, a
	// comment, a string that is only data
	profile("elsewhere", map[string]any{"id": "elsewhere", "kind": "script", "script": "# old: load(\"@gamma//x.star\", \"y\")\nload(\"@gammaray//x.star\", \"y\")\nROLE = \"gamma\"\ndef plan(req, fleet):\n    e = engine('gammaray')\n    fail(\"gamma/v1\" + ROLE)\n"})

	// nothing uses gamma any more: the build and the engine go
	st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
	if st != 200 || m["engine_removed"] != true || m["dropped_active"] != true {
		t.Fatalf("delete: %d %v", st, m)
	}
	if _, ok := d.Active("gamma"); ok || d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) {
		t.Fatal("gamma is still in the store")
	}
	_, list := e.cdo("GET", "/api/engines", "", nil)
	if strings.Contains(engToJSON(list), `"gamma"`) {
		t.Fatalf("gamma still listed: %v", list)
	}
	_, a := e.cdo("GET", "/api/audit?section=engines&action=delete&limit=10", "", nil)
	entries, _ := a["entries"].([]any)
	if len(entries) != 1 || !strings.Contains(engToJSON(entries[0]), `"engine_removed":true`) || !strings.Contains(engToJSON(entries[0]), "engine:gamma/v1") {
		t.Fatalf("audit: %v", a)
	}
	// a removal that is not of the last build does not say engine_removed
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "delta", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import delta %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("DELETE", "/api/engines/delta/v2", "", nil); st != 200 || m["engine_removed"] != false {
		t.Fatalf("delete of one of two: %d %v", st, m)
	}
}

// TestEngineDelete_LastBuildRacesAConfigWrite: the configuration is read
// at one revision for both of the store's questions (before the build is
// unlisted and after). A write in between, which could add a profile that
// names the engine, refuses the removal with a reason to try again
// (Retry-After), and the build is back as the active build.
func TestEngineDelete_LastBuildRacesAConfigWrite(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var e *env
	asked := 0
	e, _, _ = cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) {
			if asked++; asked == 2 {
				// between the two questions: a configuration write is committed
				// (the POST answers after its commit and apply)
				b, _ := json.Marshal(map[string]any{"id": "late", "kind": "script", "script": "def plan(req, fleet):\n    fail(\"x\")\n"})
				req, _ := http.NewRequest("POST", e.front.URL+"/api/config/profiles", strings.NewReader(string(b)))
				resp, err := http.DefaultClient.Do(req)
				if err != nil || resp.StatusCode != 201 {
					t.Errorf("config write: %v %v", err, resp)
				} else {
					resp.Body.Close()
				}
			}
			return nil, nil
		}
	})
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	req, _ := http.NewRequest("DELETE", e.front.URL+"/api/engines/gamma/v1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(body(t, resp)), &m)
	if resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "5" || !strings.Contains(engToJSON(m), "the configuration changed while the engine's last build was being removed") {
		t.Fatalf("delete across a config write: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	if a, ok := d.Active("gamma"); !ok || a.Build != "v1" {
		t.Fatal("the build is not back as the active build")
	}
	// asked again with no write in between: it goes
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil); st != 200 || m["engine_removed"] != true {
		t.Fatalf("retry: %d %v", st, m)
	}
}

// A broken folder (never listed) of an engine with no listed build is
// removed as on main, even while a profile names the engine: it is not the
// engine's last build (r49 review, must-fix 1, probe P5).
func TestEngineDelete_ABrokenFolderIsRemovedAsBefore(t *testing.T) {
	root := t.TempDir()
	bad := filepath.Join(root, "gamma", "broken")
	os.MkdirAll(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "engine.json"), []byte("{not json"), 0o644)
	d := enginestore.Open(root)
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	b, _ := json.Marshal(map[string]any{"id": "twin", "kind": "script", "script": "load(\"@gamma//split.star\", \"x\")\ndef plan(req, fleet):\n    fail(\"x\")\n"})
	if st, m := e.cdo("POST", "/api/config/profiles", string(b), nil); st != 201 {
		t.Fatalf("create: %d %v", st, m)
	}
	st, m := e.cdo("DELETE", "/api/engines/gamma/broken", "", nil)
	if st != 200 || m["engine_removed"] != false {
		t.Fatalf("delete of a broken folder: %d %v", st, m)
	}
	if d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "broken"}) {
		t.Fatal("the folder is still there")
	}
}

// A profile write that the configuration service has committed but not yet
// applied to the scheduler is seen: the removal reads the committed
// configuration, not the scheduler's copy (r49 review, must-fix 2, probe
// P1). The order is forced with the config.apply hook: the write is held
// after its commit while the DELETE runs.
func TestEngineDelete_LastBuildSeesACommittedWrite(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	var once sync.Once
	entered, release := make(chan struct{}), make(chan struct{})
	restore := supervise.SetHookForTest(func(p string) {
		if strings.HasPrefix(p, "config.apply") {
			once.Do(func() { close(entered); <-release })
		}
	})
	defer restore()
	done := make(chan int, 1)
	go func() {
		b, _ := json.Marshal(map[string]any{"id": "late", "kind": "script", "script": "def plan(req, fleet):\n    e = engine(\"gamma\")\n    fail(\"x\")\n"})
		req, _ := http.NewRequest("POST", e.front.URL+"/api/config/profiles", strings.NewReader(string(b)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- -1
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	<-entered // committed, not applied
	if p := e.api.conf().Profiles["late"]; p != nil {
		t.Fatal("setup: the scheduler already has the profile")
	}
	st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
	close(release)
	if ws := <-done; ws != 201 {
		t.Fatalf("profile write: %d", ws)
	}
	if st != 409 || !strings.Contains(engToJSON(m["reasons"]), "profile late") {
		t.Fatalf("delete beside a committed, unapplied write: %d %v", st, m)
	}
	if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) {
		t.Fatal("the build went")
	}
}

// regTestEngine is an engine registered only by this test file: a name the
// registry knows that no other code names.
type regTestEngine struct{ engine.Engine }

func (regTestEngine) Name() string { return "regtest-engine" }

func init() { engine.Register(regTestEngine{}) }

// An engine the registry knows (engine.Lookup: one a non-script profile may
// name, config/validate.go) keeps its last build, whatever its name: every
// registered engine is refused by the same rule, and the answer names only
// the engine the caller sent (r49 review, must-fix 3).
func TestEngineDelete_ARegisteredEngineKeepsItsLastBuild(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	names := engine.Names()
	if len(names) < 2 {
		t.Fatalf("registered engines: %v", names)
	}
	for _, eng := range names {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, eng, "v1", "linux-amd64-vulkan", eng)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", eng, st, m)
		}
		if st, m := e.cdo("POST", "/api/engines/"+eng+"/active", `{"build":"v1"}`, nil); st != 200 {
			t.Fatalf("activate %s: %d %v", eng, st, m)
		}
		st, m := e.cdo("DELETE", "/api/engines/"+eng+"/v1", "", nil)
		reasons := engToJSON(m["reasons"])
		if st != 409 || !strings.Contains(reasons, "engine "+eng+" is a registered engine") {
			t.Fatalf("%s: %d %v", eng, st, m)
		}
		for _, other := range names {
			if other != eng && strings.Contains(engToJSON(m), other) {
				t.Fatalf("%s: the answer names engine %s: %v", eng, other, m)
			}
		}
		if _, ok := d.Active(eng); !ok {
			t.Fatalf("%s: the last build went", eng)
		}
	}
}

// The answer says what is true: when the engine's last listed build goes
// but a folder of the engine that failed its check stays on disk, the
// engine is not gone (engine_removed false, last_build true), and the CLI
// says so (r49 review, probe P3).
func TestEngineDelete_LastBuildBesideABrokenFolder(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	bad := filepath.Join(d.Root(), "gamma", "broken")
	os.MkdirAll(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "engine.json"), []byte("{not json"), 0o644)
	d.Rescan()
	st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
	if st != 200 || m["engine_removed"] != false || m["last_build"] != true {
		t.Fatalf("delete beside a broken folder: %d %v", st, m)
	}
	if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "broken"}) {
		t.Fatal("the broken folder went")
	}
	_, a := e.cdo("GET", "/api/audit?section=engines&action=delete&limit=10", "", nil)
	if s := engToJSON(a["entries"]); !strings.Contains(s, `"last_build":true`) || strings.Contains(s, `"engine_removed":true`) {
		t.Fatalf("audit: %s", s)
	}
}

// The labels go with an engine's last build, and the audit keeps them: the
// delete entry's before carries the build's tags and note, and the engine
// imported again under that name shows none.
func TestEngineDelete_LastBuildAuditsItsLabels(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	arc := packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1"))
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("PATCH", "/api/engines/gamma/v1", `{"add":["stable","canary"],"note":"good on every node"}`, nil); st != 200 {
		t.Fatalf("label: %d %v", st, m)
	}
	st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
	if st != 200 || m["engine_removed"] != true {
		t.Fatalf("delete: %d %v", st, m)
	}
	_, a := e.cdo("GET", "/api/audit?section=engines&action=delete&limit=10", "", nil)
	entries, _ := a["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("audit: %v", a)
	}
	entry, _ := entries[0].(map[string]any)
	before, _ := entry["before"].(map[string]any)
	if engToJSON(before["tags"]) != `["canary","stable"]` || before["note"] != "good on every node" {
		t.Fatalf("the delete entry's before: %v", entry["before"])
	}
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 201 {
		t.Fatalf("re-import: %d %v", st, m)
	}
	_, b := e.cdo("GET", "/api/engines/gamma/v1", "", nil)
	if tags := engToJSON(b["tags"]); tags != `[]` || b["note"] != nil && b["note"] != "" {
		t.Fatalf("the re-imported build has the old labels: %v", b)
	}
}

// libPkg is platformPkg with script library files (name to source).
func libPkg(t *testing.T, eng, build string, files map[string]string) string {
	t.Helper()
	dir := platformPkg(t, eng, build, "linux-amd64-vulkan", eng+build)
	var m map[string]any
	b, _ := os.ReadFile(filepath.Join(dir, "engine.json"))
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var lib []any
	for name, src := range files {
		os.MkdirAll(filepath.Join(dir, "lib"), 0o755)
		os.WriteFile(filepath.Join(dir, "lib", name), []byte(src), 0o644)
		sum := sha256.Sum256([]byte(src))
		lib = append(lib, map[string]any{"path": "lib/" + name, "sha256": hex.EncodeToString(sum[:])})
	}
	m["lib"] = lib
	b, _ = json.Marshal(m)
	os.WriteFile(filepath.Join(dir, "engine.json"), b, 0o644)
	return dir
}

// The script check fails closed (second-look S1): a profile whose script
// calls engine() with a name that is not a literal (a module constant, a
// variable), or that loads a library file which names the engine or names
// one indirectly, is a use of every engine's last build. Each reason names
// the profile, the line, and what to do; with the name written as a
// literal the removal goes ahead.
func TestEngineDelete_LastBuildFailsClosed(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	imp := func(dir string) {
		t.Helper()
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, dir), nil); st != 201 {
			t.Fatalf("import: %d %v", st, m)
		}
	}
	imp(platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1"))
	profile := func(id, src string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"id": id, "kind": "script", "script": src})
		if st, m := e.cdo("POST", "/api/config/profiles", string(b), nil); st != 201 {
			t.Fatalf("create %s: %d %v", id, st, m)
		}
	}
	drop := func(id string) {
		t.Helper()
		if st, m := e.cdo("DELETE", "/api/config/profiles/"+id, "", nil); st != 200 {
			t.Fatalf("delete profile %s: %d %v", id, st, m)
		}
	}
	refused := func(what string, want ...string) {
		t.Helper()
		st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
		rs := engToJSON(m["reasons"])
		for _, w := range want {
			if st != 409 || !strings.Contains(rs, w) {
				t.Fatalf("%s: %d %s, want a reason with %q", what, st, rs, w)
			}
		}
		if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) {
			t.Fatalf("%s: the build went", what)
		}
	}
	tail := "def plan(req, fleet):\n    e = engine(ROLE)\n    fail(\"x\")\n"
	profile("constrole", "ROLE = \"gamma\"\n"+tail)
	refused("a module constant", `profile constrole (stage production): its script names its engine indirectly at line 3: engine(ROLE), so it cannot be proved not to use engine gamma; write the engine's name there as a literal (engine(\"\u003cname\u003e\")), or delete the profile, then remove the build again`)
	drop("constrole")
	// release review M1: the built-in under another name
	profile("alias", "E = engine\ndef plan(req, fleet):\n    e = E(\"gamma\")\n    fail(\"x\")\n")
	refused("an alias", "profile alias (stage production): its script names its engine indirectly at line 1: E = engine, so it cannot be proved not to use engine gamma")
	drop("alias")
	profile("variable", "def plan(req, fleet):\n    n = req.model\n    e = engine(name = n)\n    fail(\"x\")\n")
	refused("a variable", "profile variable (stage production): its script names its engine indirectly at line 3: engine(name = n)")
	drop("variable")

	// a library of another engine that names gamma, or names one indirectly
	imp(libPkg(t, "helper", "h1", map[string]string{"pick.star": "def pick():\n    return engine(\"gamma\")\n"}))
	imp(libPkg(t, "helper", "h2", map[string]string{"pick.star": "def pick(n):\n    return engine(n)\n"}))
	profile("viahelper", "load(\"@helper//pick.star\", \"pick\")\ndef plan(req, fleet):\n    fail(\"x\")\n")
	refused("a library",
		"profile viahelper (stage production): it loads from engine helper, whose library file @helper//pick.star (build h1) names engine gamma at line 2: engine(\\\"gamma\\\"); stop loading from helper, remove that build of helper, or delete the profile",
		"whose library file @helper//pick.star (build h2) names its engine indirectly at line 2: engine(n), so it cannot be proved not to use engine gamma")
	// and on through a library's own load
	imp(libPkg(t, "outer", "o1", map[string]string{"wrap.star": "load(\"@helper//pick.star\", \"pick\")\ndef wrap():\n    return 1\n"}))
	drop("viahelper")
	profile("viaouter", "load(\"@outer//wrap.star\", \"wrap\")\ndef plan(req, fleet):\n    fail(\"x\")\n")
	refused("a library's load", "profile viaouter (stage production): it loads from engine helper, whose library file @helper//pick.star (build h1) names engine gamma")
	drop("viaouter")

	// written as literals that name other engines: not a use
	profile("literal", "ROLE = \"gamma\"\ndef plan(req, fleet):\n    e = engine(\"other\")\n    fail(ROLE)\n")
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil); st != 200 || m["engine_removed"] != true {
		t.Fatalf("delete once every name is a literal: %d %v", st, m)
	}
}

// A last build removed while .active.json cannot be written (second-look
// S2): the answer is 200 and says the build is removed and what was not
// saved (warning), the audit entry too; the engine imported again through
// the API has no active build until it is activated.
func TestEngineDelete_LastBuildActiveNotSaved(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	arc := packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1"))
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	af := filepath.Join(d.Root(), ".active.json")
	os.Remove(af)
	os.MkdirAll(filepath.Join(af, "x"), 0o755) // the write's rename onto it fails
	st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
	w, _ := m["warning"].(string)
	if st != 200 || m["removed"] != true || m["dropped_active"] != true || m["engine_removed"] != true ||
		!strings.Contains(w, "the build is removed, but .active.json could not be written") {
		t.Fatalf("delete with .active.json unwritable: %d %v", st, m)
	}
	_, a := e.cdo("GET", "/api/audit?section=engines&action=delete&limit=10", "", nil)
	if s := engToJSON(a["entries"]); !strings.Contains(s, `"active_not_saved":`) || !strings.Contains(s, `"engine_removed":true`) {
		t.Fatalf("audit: %s", s)
	}
	if _, ok := d.Active("gamma"); ok {
		t.Fatal("gamma still has an active build")
	}
	os.RemoveAll(af)
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 201 {
		t.Fatalf("re-import: %d %v", st, m)
	}
	// an API import never activates (release review S1: the docs say so):
	// after a last build's removal the engine has no active build until
	// one is activated
	if a, ok := d.Active("gamma"); ok {
		t.Fatalf("the API import activated %v", a)
	}
	if _, l := e.cdo("GET", "/api/engines", "", nil); strings.Contains(engToJSON(l), `"active":"v1"`) {
		t.Fatalf("listed as active after the import: %v", l)
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate again: %d %v", st, m)
	}
	if a, ok := d.Active("gamma"); !ok || a.Build != "v1" {
		t.Fatalf("the engine imported again is not active: %v %v", a, ok)
	}
}

// A 409 of a removal lists its reasons twice (second-look S3): as prose
// (reasons, uses) and as uses_detail, one entry per reason in the same
// order, with a kind from a fixed set and the thing it names, so a tool
// does not match message text.
func TestEngineDelete_UsesDetail(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var uses []scheduler.EngineUse
	var holders []string
	var schedErr error
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return uses, schedErr }
		o.EngineHolders = func(string, string) []string { return holders }
	})
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	type detail struct {
		Kind, Profile, Stage, Node, Library, Message string
		Line                                         int
	}
	ask := func(build string) ([]string, []detail) {
		t.Helper()
		req, _ := http.NewRequest("DELETE", e.front.URL+"/api/engines/gamma/"+build, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Reasons []string `json:"reasons"`
			Detail  []detail `json:"uses_detail"`
		}
		if err := json.Unmarshal([]byte(body(t, resp)), &m); err != nil || resp.StatusCode != 409 {
			t.Fatalf("delete %s: %d %v", build, resp.StatusCode, err)
		}
		if len(m.Detail) != len(m.Reasons) {
			t.Fatalf("uses_detail %v beside reasons %v", m.Detail, m.Reasons)
		}
		for i := range m.Detail {
			if m.Detail[i].Message != m.Reasons[i] {
				t.Fatalf("entry %d: %q beside the reason %q", i, m.Detail[i].Message, m.Reasons[i])
			}
		}
		return m.Reasons, m.Detail
	}
	// the active build beside another: active first, then the uses
	uses = []scheduler.EngineUse{
		{Engine: "gamma", Build: "v1", Profile: "sd-a", What: "instance loaded"},
		{Engine: "gamma", Build: "v1", Profile: "sd-q", What: "queued plan"},
		{Engine: "gamma", Build: "v1", Profile: "sd-p", What: "pinned by its engines field"},
		{Profile: "sd-b", What: "script running", Unknown: true},
	}
	holders = []string{"node n1 (holds the set)", "node n2 (offline since 2026-12-28T00:00:00Z; its last report lists the set)"}
	_, got := ask("v1")
	want := []detail{{Kind: "active"}, {Kind: "instance", Profile: "sd-a"}, {Kind: "queued_plan", Profile: "sd-q"}, {Kind: "pin", Profile: "sd-p"},
		{Kind: "script_running", Profile: "sd-b"}, {Kind: "node", Node: "n1"}, {Kind: "node", Node: "n2"}}
	if len(got) != len(want) {
		t.Fatalf("uses_detail %+v", got)
	}
	for i, w := range want {
		g := got[i]
		g.Message = ""
		if g != w {
			t.Fatalf("entry %d: %+v, want %+v", i, got[i], w)
		}
	}
	// the scheduler not answering
	uses, holders, schedErr = nil, nil, errors.New("no answer")
	if _, got := ask("v2"); len(got) != 1 || got[0].Kind != "scheduler_unknown" {
		t.Fatalf("no answer: %+v", got)
	}
	schedErr = nil

	// the engine's last build: the engine-level kinds
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v2", "", nil); st != 200 {
		t.Fatalf("delete v2: %d %v", st, m)
	}
	for id, f := range map[string]map[string]any{
		"pin-other": {"script": "def plan(req, fleet):\n    fail(\"x\")\n", "engines": map[string]string{"gamma": "v9"}},
		"names":     {"script": "def plan(req, fleet):\n    e = engine(\"gamma\")\n    fail(\"x\")\n"},
		"indirect":  {"script": "ROLE = \"gamma\"\ndef plan(req, fleet):\n    e = engine(ROLE)\n    fail(\"x\")\n", "stage": "test"},
	} {
		f["id"], f["kind"] = id, "script"
		b, _ := json.Marshal(f)
		if st, m := e.cdo("POST", "/api/config/profiles", string(b), nil); st != 201 {
			t.Fatalf("create %s: %d %v", id, st, m)
		}
	}
	_, got = ask("v1")
	want = []detail{{Kind: "script_indirect", Profile: "indirect", Stage: "test", Line: 3}, {Kind: "script_mention", Profile: "names", Stage: "production", Line: 2},
		{Kind: "profile_pin", Profile: "pin-other", Stage: "production"}}
	if len(got) != len(want) {
		t.Fatalf("uses_detail %+v", got)
	}
	for i, w := range want {
		g := got[i]
		g.Message = ""
		if g != w {
			t.Fatalf("entry %d: %+v, want %+v", i, got[i], w)
		}
	}
}

// Release review M2: a build the scheduler machine's allowlist names with
// its digest is a use (local_allowlist): its removal, the engine's last
// build or not, is refused, naming the entry and what to do; once no entry
// names it, it goes.
func TestEngineDelete_ALocalAllowlistEntryKeepsTheBuild(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	entries := map[enginestore.Ref]string{}
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
		o.LocalAllowlist = func(r enginestore.Ref) (string, bool) { s, ok := entries[r]; return s, ok }
	})
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", b, st, m)
		}
	}
	entries[enginestore.Ref{Engine: "gamma", Build: "v2"}] = "gamma/v2@sha256:" + strings.Repeat("ab", 32)
	entries[enginestore.Ref{Engine: "gamma", Build: "v1"}] = "gamma/v1@sha256:" + strings.Repeat("cd", 32)
	for _, b := range []string{"v2", "v1"} { // v2 beside v1, then v1 as the last build once v2 is gone
		st, m := e.cdo("DELETE", "/api/engines/gamma/"+b, "", nil)
		want := "the scheduler machine's allowlist (LLM_SCHEDULER_LOCAL_ENGINES) names it: " + entries[enginestore.Ref{Engine: "gamma", Build: b}] +
			"; remove that entry and restart the scheduler, then remove the build"
		ds, _ := m["uses_detail"].([]any)
		var kind, entry any
		if len(ds) == 1 {
			kind, entry = ds[0].(map[string]any)["kind"], ds[0].(map[string]any)["entry"]
		}
		if st != 409 || !strings.Contains(engToJSON(m["reasons"]), want) || kind != "local_allowlist" || entry != entries[enginestore.Ref{Engine: "gamma", Build: b}] {
			t.Fatalf("delete %s named by the allowlist: %d %v", b, st, m)
		}
		delete(entries, enginestore.Ref{Engine: "gamma", Build: b})
		if st, m := e.cdo("DELETE", "/api/engines/gamma/"+b, "", nil); st != 200 {
			t.Fatalf("delete %s once no entry names it: %d %v", b, st, m)
		}
	}
}

// Release review S2: engine_removed is what the store read under its lock:
// a stray file in the engine's folder (not a build) does not make it false.
func TestEngineDelete_LastBuildBesideAStrayFile(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	os.WriteFile(filepath.Join(d.Root(), "gamma", "NOTES.txt"), []byte("x"), 0o644)
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil); st != 200 || m["engine_removed"] != true || m["last_build"] != true {
		t.Fatalf("delete beside a stray file: %d %v", st, m)
	}
}

// mergeFirst is the store, with a merge into the build landing just before
// each removal takes the store's lock (as one queued on the lock would).
type mergeFirst struct {
	*enginestore.Dir
	merge func()
}

func (m mergeFirst) RemoveBuildResult(ref enginestore.Ref, inUse func(enginestore.Ref, bool) []string) (enginestore.RemoveResult, error) {
	m.merge()
	return m.Dir.RemoveBuildResult(ref, inUse)
}

// Release review NIT: the delete's audit before is the build as the
// removal finds it, read under the store's lock: a merge that lands just
// before the removal takes the lock is in it (both platforms), not only
// what the build held when the request came in.
func TestEngineDelete_TheAuditSnapshotIsTakenUnderTheLock(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	arm := t.TempDir()
	os.MkdirAll(filepath.Join(arm, "linux-arm64-cpu"), 0o755)
	os.WriteFile(filepath.Join(arm, "linux-arm64-cpu", "server"), []byte("arm"), 0o755)
	m, err := enginestore.GenerateManifest(arm, enginestore.ManifestOptions{Engine: "gamma", Build: "v1", Exec: []string{"server"}})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(arm, "engine.json"), m, 0o644)
	merged := false
	store := mergeFirst{Dir: d, merge: func() {
		if _, err := d.ImportArchive(context.Background(), bytes.NewReader(packArchive(t, arm)), enginestore.ImportOptions{Merge: true}); err != nil {
			t.Errorf("merge: %v", err)
		}
		merged = true
	}}
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = store
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return nil, nil }
		o.EngineHolders = func(string, string) []string { return nil }
	})
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v1")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil); st != 200 || !merged {
		t.Fatalf("delete: %d %v (merged %v)", st, m, merged)
	}
	_, a := e.cdo("GET", "/api/audit?section=engines&action=delete&limit=10", "", nil)
	entries, _ := a["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("audit: %v", a)
	}
	before, _ := entries[0].(map[string]any)["before"].(map[string]any)
	if got := engToJSON(before["platforms"]); got != `["linux-amd64-vulkan","linux-arm64-cpu"]` {
		t.Fatalf("the delete's before platforms %s, want both (the merge landed before the removal)", got)
	}
}
