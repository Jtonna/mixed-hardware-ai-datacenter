package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

func engineSum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// enginePkg writes a small program package (made-up engine) and returns its folder.
func enginePkg(t *testing.T, engine, build string) string {
	t.Helper()
	dir := t.TempDir()
	srv := []byte("binary-" + build)
	put := func(rel string, b []byte) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("linux-x86_64-cuda/server", srv)
	put("linux-x86_64-cuda/data/extra.bin", []byte("extra"))
	m := map[string]any{"schema": 1, "engine": engine, "build": build, "runtime": "program",
		"platforms": map[string]any{"linux-x86_64-cuda": map[string]any{"files": []any{
			map[string]any{"path": "server", "sha256": engineSum(srv), "size": len(srv), "mode": "0755"},
			map[string]any{"path": "data/extra.bin", "sha256": engineSum([]byte("extra")), "size": 5},
		}}}}
	b, _ := json.Marshal(m)
	put("engine.json", b)
	return dir
}

func engineEnv(t *testing.T) (*env, *enginestore.Dir) {
	t.Helper()
	d := enginestore.Open(t.TempDir())
	for _, b := range []string{"b1", "b2"} {
		if _, err := d.Import(enginePkg(t, "alpha", b)); err != nil {
			t.Fatal(err)
		}
	}
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d; o.keyExpiryEvery = -1 })
	return e, d
}

func rawGet(t *testing.T, url string, hdr map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func TestEngines_ListAndSwitchActive(t *testing.T) {
	e, d := engineEnv(t)
	st, m := e.cdo("GET", "/api/engines", "", nil)
	if st != 200 {
		t.Fatalf("%d %v", st, m)
	}
	engines := m["engines"].([]any)
	if len(engines) != 1 || m["problems"] == nil {
		t.Fatalf("%v", m)
	}
	a := engines[0].(map[string]any)
	builds := a["builds"].([]any)
	if a["engine"] != "alpha" || a["active"] != "b1" || len(builds) != 2 ||
		builds[0].(map[string]any)["active"] != true || builds[1].(map[string]any)["active"] != false ||
		builds[0].(map[string]any)["runtime"] != "program" || builds[0].(map[string]any)["platforms"].([]any)[0] != "linux-x86_64-cuda" {
		t.Fatalf("%v", a)
	}

	st, m = e.cdo("POST", "/api/engines/alpha/active", `{"build":"b2","comment":"try b2"}`, nil)
	if st != 200 || m["active"] != "b2" {
		t.Fatalf("%d %v", st, m)
	}
	if r, _ := d.Active("alpha"); r.Build != "b2" {
		t.Fatalf("store active %v", r)
	}
	// audited
	_, am := e.cdo("GET", "/api/audit?section=engines", "", nil)
	if !strings.Contains(engToJSON(am), "engine:alpha") {
		t.Fatalf("no audit entry: %v", am)
	}
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/api/engines/alpha/active", `{"build":"zzz"}`, 404},
		{"/api/engines/nope/active", `{"build":"b1"}`, 404},
		{"/api/engines/alpha/active", `{}`, 400},
		{"/api/engines/alpha/active", `[`, 400},
	} {
		if st, _ := e.cdo("POST", c.path, c.body, nil); st != c.want {
			t.Errorf("%s %s: %d, want %d", c.path, c.body, st, c.want)
		}
	}
	if r, _ := d.Active("alpha"); r.Build != "b2" {
		t.Fatalf("a refused switch changed the active build: %v", r)
	}
}

func engToJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestEngines_AgentManifestAndFiles(t *testing.T) {
	e, _ := engineEnv(t)
	base := e.front.URL + "/api/pool/engines/alpha/b1"
	st, b, _ := rawGet(t, base+"/manifest", nil)
	var m map[string]any
	json.Unmarshal(b, &m)
	plat, _ := m["platforms"].(map[string]any)
	if st != 200 || m["engine"] != "alpha" || m["build"] != "b1" || m["runtime"] != "program" || plat["linux-x86_64-cuda"] == nil {
		t.Fatalf("manifest %d %s", st, b)
	}
	st, b, h := rawGet(t, base+"/files/linux-x86_64-cuda/data/extra.bin", nil)
	if st != 200 || string(b) != "extra" || h.Get("X-Checksum-Sha256") != engineSum([]byte("extra")) || h.Get("Content-Length") != "5" {
		t.Fatalf("file %d %q %v", st, b, h)
	}
	st, b, _ = rawGet(t, base+"/files/linux-x86_64-cuda/server", nil)
	if st != 200 || string(b) != "binary-b1" {
		t.Fatalf("file %d %q", st, b)
	}
	for _, c := range []struct {
		url  string
		want int
	}{
		{base + "/files/windows-arm64/server", 404},             // unknown platform
		{base + "/files/linux-x86_64-cuda/missing", 404},        // unlisted file
		{base + "/files/linux-x86_64-cuda/../engine.json", 404}, // escape: cleaned or refused, never served
		{base + "/files/linux-x86_64-cuda/%2e%2e/engine.json", 404},
		{e.front.URL + "/api/pool/engines/alpha/zzz/manifest", 404},
		{e.front.URL + "/api/pool/engines/nope/b1/manifest", 404},
	} {
		st, b, _ := rawGet(t, c.url, nil)
		if (st != c.want && !(st == 301 || st == 307 || st == 308)) || strings.Contains(string(b), `"schema"`) {
			t.Errorf("%s: %d %s, want %d", c.url, st, b, c.want)
		}
	}
}

func TestEngines_ChangedFileIs409(t *testing.T) {
	root := t.TempDir()
	d := enginestore.Open(root)
	if _, err := d.Import(enginePkg(t, "alpha", "b1")); err != nil {
		t.Fatal(err)
	}
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d })
	os.WriteFile(filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "data", "extra.bin"), []byte("EXTRA"), 0o644)
	st, b, _ := rawGet(t, e.front.URL+"/api/pool/engines/alpha/b1/files/linux-x86_64-cuda/data/extra.bin", nil)
	if st != 409 || strings.Contains(string(b), "EXTRA") {
		t.Fatalf("%d %s", st, b)
	}
}

func TestEngines_NoStoreIs503(t *testing.T) {
	e, _, _ := cfgEnvWith(t)
	for _, c := range [][2]string{{"GET", "/api/engines"}, {"POST", "/api/engines/alpha/active"},
		{"GET", "/api/pool/engines/alpha/b1/manifest"}, {"GET", "/api/pool/engines/alpha/b1/files/p/f"}} {
		if st, _ := e.cdo(c[0], c[1], `{"build":"b1"}`, nil); st != 503 {
			t.Errorf("%s %s: %d", c[0], c[1], st)
		}
	}
}

func TestEngines_EmptyStoreListsNothing(t *testing.T) {
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = enginestore.Open(filepath.Join(t.TempDir(), "absent")) })
	st, m := e.cdo("GET", "/api/engines", "", nil)
	if st != 200 || len(m["engines"].([]any)) != 0 || len(m["problems"].([]any)) != 0 {
		t.Fatalf("%d %v", st, m)
	}
}

func TestEngines_ProblemsAreListed(t *testing.T) {
	root := t.TempDir()
	d := enginestore.Open(root)
	d.Import(enginePkg(t, "alpha", "b1"))
	os.MkdirAll(filepath.Join(root, "alpha", "broken"), 0o755)
	d = enginestore.Open(root)
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d })
	st, m := e.cdo("GET", "/api/engines", "", nil)
	probs := m["problems"].([]any)
	if st != 200 || len(probs) != 1 || probs[0].(map[string]any)["path"] != "alpha/broken" || probs[0].(map[string]any)["reason"] == "" {
		t.Fatalf("%d %v", st, m)
	}
}

func TestEngines_Auth(t *testing.T) {
	e, d := engineEnv(t)
	// the route table says who may do what
	for pat, want := range map[string]access.Scope{
		"GET /api/engines":                                                  access.Observe,
		"POST /api/engines/{engine}/active":                                 access.Settings,
		"GET /api/pool/engines/{engine}/{build}/manifest":                   access.Agents,
		"GET /api/pool/engines/{engine}/{build}/files/{platform}/{path...}": access.Agents,
	} {
		if routeScopes[pat] != want {
			t.Errorf("%s: %v, want %v", pat, routeScopes[pat], want)
		}
	}
	readKey, _ := newKey(t, e, `{"name":"reader"}`) // observe only
	setKey, _ := newKey(t, e, `{"name":"admin","permissions":{"settings":"allow"}}`)

	st, _ := e.cdo("GET", "/api/engines", "", bearer(readKey))
	if st != 200 {
		t.Fatalf("observe key lists engines: %d", st)
	}
	st, m := e.cdo("POST", "/api/engines/alpha/active", `{"build":"b2"}`, bearer(readKey))
	if st != 403 || errOf(m)["type"] != "permission_denied" {
		t.Fatalf("observe key switches: %d %v", st, m)
	}
	if r, _ := d.Active("alpha"); r.Build != "b1" {
		t.Fatal("a refused request changed the active build")
	}
	st, _ = e.cdo("POST", "/api/engines/alpha/active", `{"build":"b2"}`, bearer(setKey))
	if st != 200 {
		t.Fatalf("settings key switches: %d", st)
	}
	// an unknown key is refused everywhere, including the agent routes
	bad := bearer("ptl_" + strings.Repeat("0", 32))
	for _, c := range [][2]string{{"GET", "/api/engines"}, {"POST", "/api/engines/alpha/active"}} {
		if st, _ := e.cdo(c[0], c[1], `{"build":"b1"}`, bad); st != 401 && st != 403 {
			t.Errorf("unknown key on %s %s: %d", c[0], c[1], st)
		}
	}
	// the agent routes take no key, as /api/pool/programs does
	if st, _, _ := rawGet(t, e.front.URL+"/api/pool/engines/alpha/b1/manifest", nil); st != 200 {
		t.Fatalf("agent manifest without a key: %d", st)
	}
	if st, _, _ := rawGet(t, e.front.URL+"/api/pool/engines/alpha/b1/files/linux-x86_64-cuda/server", nil); st != 200 {
		t.Fatalf("agent file without a key: %d", st)
	}
}
