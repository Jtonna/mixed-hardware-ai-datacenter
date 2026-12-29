package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/diskstat"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

func packArchive(t *testing.T, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := enginestore.Pack(dir, &buf, enginestore.PackOptions{Gzip: true}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// platformPkg is a package of engine/build with one platform folder.
func platformPkg(t *testing.T, engine, build, plat, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, plat, "server")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte(content), 0o755)
	m, err := enginestore.GenerateManifest(dir, enginestore.ManifestOptions{Engine: engine, Build: build, Exec: []string{"server"}})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "engine.json"), m, 0o644)
	return dir
}

func (e *env) bdo(method, path string, body []byte, hdr map[string]string) (int, map[string]any) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.front.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/gzip")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m == nil {
		m = map[string]any{"raw": string(b)}
	}
	return resp.StatusCode, m
}

func engineBuilds(t *testing.T, e *env, engine string) (active string, builds map[string][]any) {
	t.Helper()
	_, m := e.cdo("GET", "/api/engines", "", nil)
	builds = map[string][]any{}
	for _, v := range m["engines"].([]any) {
		ev := v.(map[string]any)
		if ev["engine"] != engine {
			continue
		}
		active, _ = ev["active"].(string)
		for _, b := range ev["builds"].([]any) {
			bv := b.(map[string]any)
			builds[bv["build"].(string)], _ = bv["platforms"].([]any)
		}
	}
	return active, builds
}

func TestEngineImport_Scopes(t *testing.T) {
	for _, pat := range []string{"POST /api/engines/import", "POST /api/engines/rescan", "DELETE /api/engines/{engine}/{build}"} {
		if routeScopes[pat] != access.Settings {
			t.Errorf("%s: %v, want settings", pat, routeScopes[pat])
		}
	}
}

func TestEngineImport_ImportMergeRescanDelete(t *testing.T) {
	e, d := engineEnv(t) // alpha b1 (active), b2

	// a new engine: 201, listed at once, not active
	beta := packArchive(t, platformPkg(t, "beta", "v1", "linux-amd64-vulkan", "vk"))
	st, m := e.bdo("POST", "/api/engines/import", beta, map[string]string{"X-Comment": "first import"})
	if st != 201 || m["created"] != true || m["activated"] != false || m["archive_sha256"] == "" || m["archive_bytes"] != float64(len(beta)) {
		t.Fatalf("import: %d %v", st, m)
	}
	if active, builds := engineBuilds(t, e, "beta"); active != "" || len(builds["v1"]) != 1 {
		t.Fatalf("listed: %q %v", active, builds)
	}
	// the same archive: 200, unchanged
	if st, m := e.bdo("POST", "/api/engines/import", beta, nil); st != 200 || m["unchanged"] != true {
		t.Fatalf("again: %d %v", st, m)
	}
	// other content, same name: 409
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "beta", "v1", "linux-amd64-vulkan", "VK2")), nil); st != 409 {
		t.Fatalf("other content: %d %v", st, m)
	}
	// not an archive: 400
	if st, m := e.bdo("POST", "/api/engines/import", []byte("hello"), nil); st != 400 {
		t.Fatalf("junk: %d %v", st, m)
	}
	// merge: a second platform into the active build alpha/b1
	cuda := packArchive(t, platformPkg(t, "alpha", "b1", "linux-amd64-vulkan", "alpha-vk"))
	if st, _ := e.bdo("POST", "/api/engines/import", cuda, nil); st != 409 {
		t.Fatalf("existing build without merge: %d", st)
	}
	if st, _ := e.bdo("POST", "/api/engines/import?merge=all", cuda, nil); st != 400 {
		t.Fatalf("merge=all: %d", st)
	}
	st, m = e.bdo("POST", "/api/engines/import?merge=platform", cuda, nil)
	if st != 200 || engToJSON(m["added"]) != `["linux-amd64-vulkan"]` || m["active"] != "b1" {
		t.Fatalf("merge: %d %v", st, m)
	}
	if active, builds := engineBuilds(t, e, "alpha"); active != "b1" || len(builds["b1"]) != 2 {
		t.Fatalf("after merge: %q %v", active, builds)
	}
	st2, b, _ := rawGet(t, e.front.URL+"/api/pool/engines/alpha/b1/files/linux-amd64-vulkan/server", nil)
	if st2 != 200 || string(b) != "alpha-vk" {
		t.Fatalf("merged file: %d %q", st2, b)
	}
	st2, b, _ = rawGet(t, e.front.URL+"/api/pool/engines/alpha/b1/files/linux-x86_64-cuda/server", nil)
	if st2 != 200 || string(b) != "binary-b1" {
		t.Fatalf("old file after merge: %d %q", st2, b)
	}

	// rescan: a package placed by hand appears; a broken one is listed
	other := enginestore.Open(d.Root())
	if _, err := other.Import(enginePkg(t, "gamma", "g1")); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(d.Root(), "gamma", "broken"), 0o755)
	st, m = e.cdo("POST", "/api/engines/rescan", "", nil)
	if st != 200 || engToJSON(m["added"]) != `["gamma/g1"]` || len(m["problems"].([]any)) != 1 {
		t.Fatalf("rescan: %d %v", st, m)
	}
	if a, _ := d.Active("alpha"); a.Build != "b1" {
		t.Fatal("rescan changed the active build")
	}

	// delete: the active build is refused, another goes
	if st, m := e.cdo("DELETE", "/api/engines/alpha/b1", "", nil); st != 409 || !strings.Contains(engToJSON(m), "active") {
		t.Fatalf("delete active: %d %v", st, m)
	}
	if st, m := e.cdo("DELETE", "/api/engines/alpha/b2", "", nil); st != 200 || m["removed"] != true {
		t.Fatalf("delete: %d %v", st, m)
	}
	if _, builds := engineBuilds(t, e, "alpha"); builds["b2"] != nil {
		t.Fatal("b2 still listed")
	}
	if st, _ := e.cdo("DELETE", "/api/engines/alpha/b2", "", nil); st != 404 {
		t.Fatalf("delete again: %d", st)
	}
	if st, _ := e.cdo("DELETE", "/api/engines/gamma/broken", "", nil); st != 200 {
		t.Fatalf("delete a broken build: %d", st)
	}

	// the audit log has the imports, the refusals, the rescan and the delete
	_, m = e.cdo("GET", "/api/audit?section=engines&limit=100", "", nil)
	actions := map[string]int{}
	for _, en := range m["entries"].([]any) {
		actions[en.(map[string]any)["action"].(string)]++
	}
	if actions["import"] != 3 || actions["import_refused"] != 3 || actions["update"] != 1 || actions["delete"] != 2 {
		t.Fatalf("audit actions %v", actions)
	}
	if !strings.Contains(engToJSON(m), "first import") || strings.Contains(engToJSON(m), "alpha-vk") {
		t.Fatalf("audit: comment missing or file content logged: %v", m)
	}
	// /api/system says what is set
	_, sys := e.cdo("GET", "/api/system", "", nil)
	eng, _ := sys["engines"].(map[string]any)
	if eng["engine_import"] != "on" || eng["dir"] == nil || eng["limits"].(map[string]any)["max_bytes"].(float64) < 2<<30 {
		t.Fatalf("/api/system engines: %v", eng)
	}
}

func TestEngineImport_SwitchOff(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d; o.EngineImport.Off = true })
	arc := packArchive(t, platformPkg(t, "beta", "v1", "linux-amd64-vulkan", "vk"))
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 403 || !strings.Contains(engToJSON(m), "engine_import is off") {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, _ := e.cdo("POST", "/api/engines/rescan", "", nil); st != 403 {
		t.Fatalf("rescan: %d", st)
	}
	if st, _ := e.cdo("DELETE", "/api/engines/beta/v1", "", nil); st != 403 {
		t.Fatalf("delete: %d", st)
	}
	if len(d.List()) != 0 {
		t.Fatal("imported while off")
	}
	_, sys := e.cdo("GET", "/api/system", "", nil)
	if sys["engines"].(map[string]any)["engine_import"] != "off" {
		t.Fatalf("%v", sys["engines"])
	}
	if _, m := e.cdo("GET", "/api/engines", "", nil); m["engine_import"] != "off" {
		t.Fatalf("%v", m)
	}
}

func TestEngineImport_DiskReserveIs507(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.diskStat = func(string) (diskstat.FS, error) { return diskstat.FS{Total: 2 << 30, Free: 512 << 20}, nil }
	})
	arc := packArchive(t, platformPkg(t, "beta", "v1", "linux-amd64-vulkan", "vk"))
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 507 || !strings.Contains(engToJSON(m), "free") {
		t.Fatalf("%d %v", st, m)
	}
	if len(d.List()) != 0 {
		t.Fatal("imported")
	}
}

func TestEngineImport_LimitsAndKeys(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.keyExpiryEvery = -1
		o.EngineImport.Limits = enginestore.Limits{MaxBytes: 4, MaxFiles: 2}
	})
	arc := packArchive(t, platformPkg(t, "beta", "v1", "linux-amd64-vulkan", "a longer program"))
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 413 {
		t.Fatalf("over the limit: %d %v", st, m)
	}
	// a Content-Length over the archive cap is refused before reading
	big := bytes.Repeat([]byte{0}, int((enginestore.Limits{MaxBytes: 4, MaxFiles: 2}).ArchiveCap())+10)
	if st, m := e.bdo("POST", "/api/engines/import", big, nil); st != 413 {
		t.Fatalf("content length: %d %v", st, m)
	}
	readKey, _ := newKey(t, e, `{"name":"reader"}`)
	if st, m := e.bdo("POST", "/api/engines/import", arc, bearer(readKey)); st != 403 || errOf(m)["type"] != "permission_denied" {
		t.Fatalf("observe key imports: %d %v", st, m)
	}
	if st, _ := e.cdo("DELETE", "/api/engines/beta/v1", "", bearer(readKey)); st != 403 {
		t.Fatalf("observe key deletes: %d", st)
	}
	if len(d.List()) != 0 {
		t.Fatal("something was imported")
	}
	ents, _ := os.ReadDir(d.Root())
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), ".staging-") {
			t.Fatalf("staging left: %s", en.Name())
		}
	}
}

// TestEngineImport_DeleteRefusedWhileANodeHolds: a build a node holds (or
// may hold) is not removed; the 409 names the node; once no node holds it,
// the removal goes ahead.
func TestEngineImport_DeleteRefusedWhileANodeHolds(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var holders []string
	var asked []string
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.EngineHolders = func(engine, build string) []string {
			asked = append(asked, engine+"/"+build)
			return holders
		}
	})
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v2"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	holders = []string{"node ps5-b (holds the set)", "node ps5-c (offline since 2026-12-27T20:00:00Z; its last report lists the set)"}
	st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil)
	if st != 409 || !strings.Contains(engToJSON(m), "node ps5-b (holds the set)") || !strings.Contains(engToJSON(m), "ps5-c (offline since") {
		t.Fatalf("delete while held: %d %v", st, m)
	}
	if uses, _ := m["uses"].([]any); len(uses) != 2 {
		t.Fatalf("uses: %v", m["uses"])
	}
	if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) || len(asked) == 0 || asked[0] != "gamma/v1" {
		t.Fatalf("on disk %v, asked %v", d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}), asked)
	}
	holders = nil
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil); st != 200 {
		t.Fatalf("delete once released: %d %v", st, m)
	}
}

// TestEngineImport_DeleteRefusedWhileAScriptRuns: while a profile script
// runs and has not planned, every build counts as used: the delete is a 409
// that names the profile, says why and to try again, and carries
// Retry-After; when any use does not pass by itself (an instance) there is
// no Retry-After; once the script has planned elsewhere the delete goes ahead.
func TestEngineImport_DeleteRefusedWhileAScriptRuns(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var uses []scheduler.EngineUse
	var usesErr error
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return uses, usesErr }
	})
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v2"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	del := func() (*http.Response, map[string]any) {
		req, _ := http.NewRequest("DELETE", e.front.URL+"/api/engines/gamma/v1", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(body(t, resp)), &m)
		return resp, m
	}
	uses = []scheduler.EngineUse{{Profile: "sd-big", What: "script running", Unknown: true}}
	resp, m := del()
	want := "profile sd-big (its script is running and may name this build; try again when it has planned)"
	if resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "5" || !strings.Contains(engToJSON(m), want) {
		t.Fatalf("delete while a script runs: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	if got, _ := m["uses"].([]any); len(got) != 1 || got[0] != want {
		t.Fatalf("uses: %v", m["uses"])
	}
	if msg, _ := m["error"].(map[string]any); msg["type"] != "conflict" {
		t.Fatalf("error: %v", m["error"])
	}
	usesErr = errors.New("busy")
	if resp, m := del(); resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "5" || !strings.Contains(engToJSON(m), "did not say whether it is in use") {
		t.Fatalf("delete when the scheduler does not answer: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	usesErr = nil
	uses = []scheduler.EngineUse{{Engine: "gamma", Build: "v1", Profile: "sd-small", What: "instance loaded"}}
	if resp, m := del(); resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "" || !strings.Contains(engToJSON(m), "profile sd-small (instance loaded)") {
		t.Fatalf("delete while an instance uses it: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	// a running script beside a use that does not pass: a retry alone
	// cannot help, so no Retry-After; both reasons are listed
	uses = []scheduler.EngineUse{{Profile: "sd-big", What: "script running", Unknown: true},
		{Engine: "gamma", Build: "v1", Profile: "sd-small", What: "instance loaded"}}
	if resp, m := del(); resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "" || len(m["reasons"].([]any)) != 2 {
		t.Fatalf("delete while a script runs and an instance uses it: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) {
		t.Fatal("v1 went while in use")
	}
	uses = []scheduler.EngineUse{{Engine: "gamma", Build: "v2", Profile: "sd-big", What: "queued plan"}}
	if resp, m := del(); resp.StatusCode != 200 {
		t.Fatalf("delete once the script planned v2: %d %v", resp.StatusCode, m)
	}
}

// TestEngineImport_DeleteOfTheActiveBuildGivesEveryReason: a delete of the
// active build that is also in use answers 409 with every reason at once:
// active first (the message as before), then the instances, queued plans,
// running scripts and nodes; no Retry-After (being active does not pass).
func TestEngineImport_DeleteOfTheActiveBuildGivesEveryReason(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var uses []scheduler.EngineUse
	var holders []string
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return uses, nil }
		o.EngineHolders = func(string, string) []string { return holders }
	})
	// two builds: with another build to make active, the active one stays
	// (an engine's last build may go: engineremovelast_test.go)
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v1"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	del := func() (*http.Response, map[string]any) {
		req, _ := http.NewRequest("DELETE", e.front.URL+"/api/engines/gamma/v1", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(body(t, resp)), &m)
		return resp, m
	}
	const active = "that build is the active build of its engine: gamma/v1; make another build active first (POST /api/engines/gamma/active)"
	// active alone: the answer as before
	resp, m := del()
	if msg, _ := m["error"].(map[string]any); resp.StatusCode != 409 || msg["message"] != active {
		t.Fatalf("active only: %d %v", resp.StatusCode, m)
	}
	uses = []scheduler.EngineUse{
		{Engine: "gamma", Build: "v1", Profile: "sd-a", What: "instance loaded"},
		{Engine: "gamma", Build: "v1", Profile: "sd-b", What: "queued plan"},
		{Profile: "sd-c", What: "script running", Unknown: true},
		{Engine: "gamma", Build: "v2", Profile: "sd-d", What: "instance loaded"}, // another build: not a reason
	}
	holders = []string{"node n1 (holds the set)"}
	want := []string{active,
		"profile sd-a (instance loaded)",
		"profile sd-b (queued plan)",
		"profile sd-c (its script is running and may name this build; try again when it has planned)",
		"node n1 (holds the set)"}
	resp, m = del()
	if resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "" {
		t.Fatalf("several reasons: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	got, _ := m["reasons"].([]any)
	if len(got) != len(want) {
		t.Fatalf("reasons: %v", m["reasons"])
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("reason %d: %v, want %q", i, got[i], w)
		}
	}
	msg, _ := m["error"].(map[string]any)
	text, _ := msg["message"].(string)
	if !strings.HasPrefix(text, active+"; it is also in use: ") {
		t.Fatalf("message: %q", text)
	}
	for _, w := range want[1:] {
		if !strings.Contains(text, w) {
			t.Fatalf("message lacks %q: %q", w, text)
		}
	}
	if u, _ := m["uses"].([]any); len(u) != 4 {
		t.Fatalf("uses: %v", m["uses"])
	}
	if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) {
		t.Fatal("the build went")
	}
}

// TestEngineImport_MissingFolderIs409: a build listed with no folder (a
// merge's swap left it aside) is not merged into, imported over or
// deleted: 409 saying to rescan; after the rescan the merge goes ahead.
func TestEngineImport_MissingFolderIs409(t *testing.T) {
	root := t.TempDir()
	d := enginestore.Open(root)
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d })
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "v")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if err := os.Rename(filepath.Join(root, "gamma", "v1"), filepath.Join(root, ".staging-aside-0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	cuda := packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-cuda", "c"))
	for _, c := range []struct {
		method, path string
		body         []byte
	}{{"POST", "/api/engines/import?merge=platform", cuda}, {"POST", "/api/engines/import", cuda}, {"DELETE", "/api/engines/gamma/v1", nil}} {
		if st, m := e.bdo(c.method, c.path, c.body, nil); st != 409 || !strings.Contains(engToJSON(m), "folder is missing") || !strings.Contains(engToJSON(m), "rescan") {
			t.Fatalf("%s %s: %d %v", c.method, c.path, st, m)
		}
	}
	if st, m := e.cdo("POST", "/api/engines/rescan", "", nil); st != 200 {
		t.Fatalf("rescan: %d %v", st, m)
	}
	if st, m := e.bdo("POST", "/api/engines/import?merge=platform", cuda, nil); st != 200 && st != 201 {
		t.Fatalf("merge after the rescan: %d %v", st, m)
	}
	if p, _ := d.Get(enginestore.Ref{Engine: "gamma", Build: "v1"}); len(p.Platforms) != 2 {
		t.Fatalf("platforms: %v", p.Platforms)
	}
}

// stalledImport starts an import whose body sends head and then nothing
// until the returned writer is closed; the answer arrives on the channel.
func stalledImport(t *testing.T, e *env, head []byte) (*io.PipeWriter, <-chan int) {
	t.Helper()
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", e.front.URL+"/api/engines/import", pr)
		req.Header.Set("Content-Type", "application/gzip")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	go func() { pw.Write(head) }()
	return pw, done
}

// TestEngineImport_UploadDeadlines: a client that stops sending is cut off
// after the idle timeout, a slow one at the whole-upload timeout; both 408,
// audited, nothing left in the store.
func TestEngineImport_UploadDeadlines(t *testing.T) {
	root := t.TempDir()
	d := enginestore.Open(root)
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.EngineImport.IdleTimeout = 300 * time.Millisecond
		o.EngineImport.Timeout = 1500 * time.Millisecond
	})
	arc := packArchive(t, platformPkg(t, "delta", "v1", "linux-amd64-vulkan", strings.Repeat("x", 1<<16)))

	pw, done := stalledImport(t, e, arc[:512])
	select {
	case st := <-done:
		if st != http.StatusRequestTimeout {
			t.Fatalf("idle: %d", st)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled upload was not cut off")
	}
	pw.Close()

	// slow: a few bytes every 100 ms never idles, but passes the whole limit
	pr, pw2 := io.Pipe()
	go func() {
		for i := 0; i < len(arc); i += 16 {
			if _, err := pw2.Write(arc[i:min(i+16, len(arc))]); err != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		pw2.Close()
	}()
	t0 := time.Now()
	req, _ := http.NewRequest("POST", e.front.URL+"/api/engines/import", pr)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	pw2.CloseWithError(io.ErrClosedPipe)
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(string(b), "LLM_SCHEDULER_ENGINE_IMPORT_TIMEOUT") || time.Since(t0) > 8*time.Second {
		t.Fatalf("slow: %d %s after %s", resp.StatusCode, b, time.Since(t0))
	}
	if len(d.List()) != 0 {
		t.Fatal("a timed-out import was kept")
	}
	ents, _ := os.ReadDir(root)
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), ".staging-") {
			t.Fatalf("staging left: %s", en.Name())
		}
	}
	// the store takes the next import
	if st, m := e.bdo("POST", "/api/engines/import", arc, nil); st != 201 {
		t.Fatalf("after: %d %v", st, m)
	}
}

// TestEngineImport_OneAtATime: while one import is under way a second is
// refused with 429 and Retry-After; it succeeds once the first has ended.
func TestEngineImport_OneAtATime(t *testing.T) {
	root := t.TempDir()
	d := enginestore.Open(root)
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d })
	first := packArchive(t, platformPkg(t, "eps", "v1", "linux-amd64-vulkan", "a"))
	second := packArchive(t, platformPkg(t, "eps", "v2", "linux-amd64-vulkan", "b"))
	pw, done := stalledImport(t, e, first[:len(first)/2])
	staging := func() bool {
		ents, _ := os.ReadDir(root)
		for _, en := range ents {
			if strings.HasPrefix(en.Name(), ".staging-") {
				return true
			}
		}
		return false
	}
	for t0 := time.Now(); !staging(); time.Sleep(10 * time.Millisecond) {
		if time.Since(t0) > 5*time.Second {
			t.Fatal("the first import never started")
		}
	}
	req, _ := http.NewRequest("POST", e.front.URL+"/api/engines/import", bytes.NewReader(second))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "30" || !strings.Contains(string(b), "one at a time") {
		t.Fatalf("second import while the first runs: %d %v %s", resp.StatusCode, resp.Header, b)
	}
	pw.Write(first[len(first)/2:])
	pw.Close()
	if got := <-done; got != 201 {
		t.Fatalf("first: %d", got)
	}
	if st, m := e.bdo("POST", "/api/engines/import", second, nil); st != 201 {
		t.Fatalf("second after the first: %d %v", st, m)
	}
}

// TestEngineImport_DeleteRefusedWhileAProfilePinsIt: a build a script
// profile pins (its engines field) is in use for as long as the pin stays:
// 409 naming the profile, and no Retry-After, since a retry alone cannot
// help (the profile must change).
func TestEngineImport_DeleteRefusedWhileAProfilePinsIt(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	var uses []scheduler.EngineUse
	e, _, _ := cfgEnvWith(t, func(o *Options) {
		o.Engines = d
		o.SchedulerEngineUses = func(context.Context) ([]scheduler.EngineUse, error) { return uses, nil }
	})
	for _, b := range []string{"v1", "v2"} {
		if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", b, "linux-amd64-vulkan", b)), nil); st != 201 {
			t.Fatalf("import %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"v2"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	uses = []scheduler.EngineUse{{Engine: "gamma", Build: "v1", Profile: "twin", What: "pinned by its engines field"}}
	req, _ := http.NewRequest("DELETE", e.front.URL+"/api/engines/gamma/v1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(body(t, resp)), &m)
	if resp.StatusCode != 409 || resp.Header.Get("Retry-After") != "" || !strings.Contains(engToJSON(m), "profile twin (pinned by its engines field)") {
		t.Fatalf("delete of a pinned build: %d %v %v", resp.StatusCode, resp.Header, m)
	}
	if !d.OnDisk(enginestore.Ref{Engine: "gamma", Build: "v1"}) {
		t.Fatal("the pinned build went")
	}
}

// TestEngineImport_ProfilePinRoundTrip: a script profile's engines pin is
// kept by a write and shown by the profile read; a malformed name is
// refused on the write, naming the field.
func TestEngineImport_ProfilePinRoundTrip(t *testing.T) {
	e, _, _ := cfgEnv(t)
	src := "def plan(req, fleet):\n    fail(\"x\")\n"
	body := func(build string) string {
		b, _ := json.Marshal(map[string]any{"id": "twin", "kind": "script", "script": src, "engines": map[string]string{"gamma": build}})
		return string(b)
	}
	if st, m := e.cdo("POST", "/api/config/profiles", body("v1"), nil); st != 201 {
		t.Fatalf("create: %d %v", st, m)
	}
	st, m := e.cdo("GET", "/api/config/profiles/twin", "", nil)
	prof, _ := m["profile"].(map[string]any)
	if pins, _ := prof["engines"].(map[string]any); st != 200 || pins["gamma"] != "v1" || len(pins) != 1 {
		t.Fatalf("read: %d %v", st, m)
	}
	if st, m := e.cdo("POST", "/api/config/profiles", strings.Replace(body("V/1"), "twin", "twin2", 1), nil); st != 400 || !strings.Contains(engToJSON(m), "engines") {
		t.Fatalf("a malformed pin: %d %v", st, m)
	}
}
