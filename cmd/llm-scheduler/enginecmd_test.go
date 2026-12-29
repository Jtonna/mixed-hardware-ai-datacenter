package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

func runEngine(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := realMain(append([]string{"engine"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func TestEngineCLI_ManifestPackAndAPICommands(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	write("linux-amd64-vulkan/sd-server", "server")
	write("linux-amd64-vulkan/libggml.so.1", "lib")
	write("linux-amd64-vulkan/LICENSE", "text")

	if code, _, errs := runEngine(t, "manifest", dir); code != 1 || !strings.Contains(errs, "--engine") {
		t.Fatalf("manifest without names: %d %s", code, errs)
	}
	code, out, errs := runEngine(t, "manifest", dir, "--engine", "sdcpp", "--build", "75c49f8", "--exec", "sd-server", "--exec", "*.so*")
	if code != 0 || !strings.Contains(out, "sdcpp/75c49f8") || !strings.Contains(out, "linux-amd64-vulkan (3 files)") {
		t.Fatalf("manifest: %d %s %s", code, out, errs)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "engine.json"))
	if !strings.Contains(string(b), `"0755"`) {
		t.Fatalf("modes: %s", b)
	}
	arc := filepath.Join(t.TempDir(), "sd.tar.gz")
	if code, _, errs := runEngine(t, "pack", dir, "-o", filepath.Join(t.TempDir(), "x.zip")); code != 2 {
		t.Fatalf("pack .zip: %d %s", code, errs)
	}
	write("linux-amd64-vulkan/stray", "x")
	if code, _, errs := runEngine(t, "pack", dir, "-o", arc); code != 1 || !strings.Contains(errs, "not listed") {
		t.Fatalf("pack with a stray file: %d %s", code, errs)
	}
	if _, err := os.Stat(arc); err == nil {
		t.Fatal("a failed pack left its archive")
	}
	code, out, errs = runEngine(t, "pack", dir, "-o", arc, "--manifest")
	if code != 0 || !strings.Contains(out, "4 files") {
		t.Fatalf("pack --manifest: %d %s %s", code, out, errs)
	}

	// the API commands against a small stand-in that imports into a real store
	store := enginestore.Open(t.TempDir())
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" auth="+r.Header.Get("Authorization"))
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/engines/import":
			if r.ContentLength <= 0 || r.Header.Get("Content-Type") != "application/gzip" {
				http.Error(w, "no length or type", 400)
				return
			}
			res, err := store.ImportArchive(r.Context(), r.Body, enginestore.ImportOptions{Merge: r.URL.Query().Get("merge") == "platform"})
			if err != nil {
				w.WriteHeader(409)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": err.Error()}})
				return
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"engine": res.Engine, "build": res.Build, "created": res.Created, "unchanged": res.Unchanged, "platforms": res.Platforms,
				"files": res.Files, "bytes": res.Bytes, "archive_sha256": res.SHA256})
		case r.Method == "GET" && r.URL.Path == "/api/engines":
			io.WriteString(w, `{"engines":[{"engine":"sdcpp","builds":[{"build":"75c49f8","runtime":"program","active":false,"platforms":["linux-amd64-vulkan"]}]}],"problems":[],"engine_import":"on"}`)
		case r.Method == "POST" && r.URL.Path == "/api/engines/sdcpp/active":
			io.WriteString(w, `{"engine":"sdcpp","active":"75c49f8"}`)
		case r.Method == "DELETE" && r.URL.Path == "/api/engines/sdcpp/last":
			io.WriteString(w, `{"engine":"sdcpp","build":"last","removed":true,"dropped_active":true,"engine_removed":true}`)
		case r.Method == "DELETE" && r.URL.Path == "/api/engines/sdcpp/notsaved":
			io.WriteString(w, `{"engine":"sdcpp","build":"notsaved","removed":true,"dropped_active":true,"engine_removed":true,"last_build":true,"warning":"the build is removed, but .active.json could not be written"}`)
		case r.Method == "DELETE" && r.URL.Path == "/api/engines/sdcpp/lastlisted":
			io.WriteString(w, `{"engine":"sdcpp","build":"lastlisted","removed":true,"dropped_active":true,"engine_removed":false,"last_build":true}`)
		case r.Method == "DELETE" && r.URL.Path == "/api/engines/sdcpp/old":
			io.WriteString(w, `{"engine":"sdcpp","build":"old","removed":true,"dropped_active":false,"engine_removed":false}`)
		case r.Method == "DELETE":
			w.WriteHeader(409)
			io.WriteString(w, `{"error":{"message":"that build is in use"},"uses":["profile flux (instance ready)"]}`)
		case r.Method == "POST" && r.URL.Path == "/api/engines/rescan":
			io.WriteString(w, `{"packages":1,"added":[],"removed":[],"problems":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv(envSchedURL, srv.URL)
	t.Setenv(envSchedKey, "ptl_test")
	code, out, errs = runEngine(t, "import", arc, "--comment", "canary")
	if code != 0 || !strings.Contains(out, "imported sdcpp/75c49f8") || !strings.Contains(out, "engine activate sdcpp 75c49f8") {
		t.Fatalf("import: %d %s %s", code, out, errs)
	}
	if _, ok := store.Get(enginestore.Ref{Engine: "sdcpp", Build: "75c49f8"}); !ok {
		t.Fatal("not imported")
	}
	if code, out, errs := runEngine(t, "import", arc); code != 0 || !strings.Contains(out, "unchanged") {
		t.Fatalf("import again: %d %s %s", code, out, errs)
	}
	if code, out, _ := runEngine(t, "list"); code != 0 || !strings.Contains(out, "75c49f8") || !strings.Contains(out, "linux-amd64-vulkan") {
		t.Fatalf("list: %d %s", code, out)
	}
	if code, out, _ := runEngine(t, "activate", "sdcpp", "75c49f8"); code != 0 || !strings.Contains(out, "active build 75c49f8") {
		t.Fatalf("activate: %d %s", code, out)
	}
	if code, _, errs := runEngine(t, "rm", "sdcpp", "75c49f8"); code != 1 || !strings.Contains(errs, "in use by profile flux") {
		t.Fatalf("rm: %d %s", code, errs)
	}
	if code, out, _ := runEngine(t, "rm", "sdcpp", "last"); code != 0 || !strings.Contains(out, "the last build of engine sdcpp: the engine is no longer in the store") {
		t.Fatalf("rm of the last build: %d %s", code, out)
	}
	if code, out, errs := runEngine(t, "rm", "sdcpp", "notsaved"); code != 0 || !strings.Contains(out, "the engine is no longer in the store") ||
		!strings.Contains(errs, "warning: the build is removed, but .active.json could not be written") {
		t.Fatalf("rm with a warning: %d %s %s", code, out, errs)
	}
	if code, out, _ := runEngine(t, "rm", "sdcpp", "lastlisted"); code != 0 || !strings.Contains(out, "the last listed build of engine sdcpp; folders of the engine that failed their check are still on disk") {
		t.Fatalf("rm of the last listed build: %d %s", code, out)
	}
	if code, out, _ := runEngine(t, "rm", "sdcpp", "old"); code != 0 || out != "removed sdcpp/old\n" {
		t.Fatalf("rm of one build: %d %q", code, out)
	}
	if code, out, _ := runEngine(t, "rescan", "--url", srv.URL); code != 0 || !strings.Contains(out, "1 packages") {
		t.Fatalf("rescan: %d %s", code, out)
	}
	if !strings.Contains(seen[0], "comment=canary") || !strings.Contains(seen[0], "auth=Bearer ptl_test") {
		t.Fatalf("requests: %v", seen)
	}
	if code, _, _ := runEngine(t, "bogus"); code != 2 {
		t.Fatal("unknown command")
	}
}
