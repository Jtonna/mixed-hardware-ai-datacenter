package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fixture engine names are made up for the tests; the store does not care.
const testImage = "registry.example/acme/engine@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func put(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeManifest(t *testing.T, dir string, m map[string]any) {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "engine.json", b)
}

func fileEntry(path string, content []byte, mode string) map[string]any {
	e := map[string]any{"path": path, "sha256": sum(content), "size": len(content)}
	if mode != "" {
		e["mode"] = mode
	}
	return e
}

// programPkg builds a valid program package folder.
func programPkg(t *testing.T, engine, build string) string {
	t.Helper()
	dir := t.TempDir()
	srv := []byte("server-binary-" + build)
	helper := []byte("helper")
	tool := []byte("tool-binary")
	lib := []byte("def plan(req, fleet): pass\n")
	put(t, dir, "linux-x86_64-cuda/engine-server", srv)
	put(t, dir, "linux-x86_64-cuda/bin/helper", helper)
	put(t, dir, "tools/linux-x86_64/probe-tool", tool)
	put(t, dir, "lib/split.star", lib)
	writeManifest(t, dir, map[string]any{
		"schema": 1, "engine": engine, "build": build, "runtime": "program",
		"platforms": map[string]any{"linux-x86_64-cuda": map[string]any{"files": []any{
			fileEntry("engine-server", srv, "0755"), fileEntry("bin/helper", helper, "")}}},
		"tools": map[string]any{"linux-x86_64": map[string]any{"files": []any{fileEntry("probe-tool", tool, "0755")}}},
		"lib":   []any{map[string]any{"path": "lib/split.star", "sha256": sum(lib)}},
	})
	return dir
}

func containerPkg(t *testing.T, engine, build, image string) string {
	t.Helper()
	dir := t.TempDir()
	writeManifest(t, dir, map[string]any{"schema": 1, "engine": engine, "build": build, "runtime": "container",
		"image": map[string]any{"ref": image}})
	return dir
}

func TestMissingAndEmptyStoreAreNormal(t *testing.T) {
	for _, root := range []string{"", filepath.Join(t.TempDir(), "nope"), t.TempDir()} {
		d := Open(root)
		if len(d.List()) != 0 || len(d.Problems()) != 0 {
			t.Fatalf("root %q: list %v problems %v", root, d.List(), d.Problems())
		}
		if _, ok := d.Active("x"); ok {
			t.Fatal("active in an empty store")
		}
	}
	if _, err := Open("").Import(t.TempDir()); !errors.Is(err, ErrNoRoot) {
		t.Fatalf("import without a root: %v", err)
	}
}

func TestImportValidProgramPackage(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	if ref != (Ref{"alpha", "b1"}) {
		t.Fatalf("ref %v", ref)
	}
	p, ok := d.Get(ref)
	if !ok || p.Runtime != RuntimeProgram || len(p.Platforms["linux-x86_64-cuda"]) != 2 || len(p.Tools["linux-x86_64"]) != 1 ||
		string(p.Lib["split.star"]) != "def plan(req, fleet): pass\n" {
		t.Fatalf("package: %+v", p)
	}
	if got := p.Platforms["linux-x86_64-cuda"][1].Mode; got != "0644" {
		t.Fatalf("default mode %q", got)
	}
	// the first build of an engine becomes active
	if a, ok := d.Active("alpha"); !ok || a != ref {
		t.Fatalf("active %v %v", a, ok)
	}
	rc, f, err := d.Open(ref, "linux-x86_64-cuda", "bin/helper")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "helper" || f.Size != 6 {
		t.Fatalf("open: %q %+v", b, f)
	}
	tp, err := d.ToolPath(ref, "linux-x86_64", "probe-tool")
	if err != nil || !strings.HasPrefix(tp, root) {
		t.Fatalf("tool path %q %v", tp, err)
	}
	// a second build does not take over
	ref2, err := d.Import(programPkg(t, "alpha", "b2"))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := d.Active("alpha"); a == ref2 {
		t.Fatal("a later import became active on its own")
	}
	if _, err := d.Import(programPkg(t, "alpha", "b2")); !errors.Is(err, ErrExists) {
		t.Fatalf("second import of the same build: %v", err)
	}
	if l := d.List(); len(l) != 2 || l[0].Build != "b1" || l[1].Build != "b2" {
		t.Fatalf("list %v", l)
	}
	// nothing is left behind in staging
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("staging left: %s", e.Name())
		}
	}
	// a fresh open reads the same thing from disk
	if l := Open(root).List(); len(l) != 2 {
		t.Fatalf("reopen: %v", l)
	}
}

func TestImportValidContainerPackage(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(containerPkg(t, "gamma", "v1", testImage))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := d.Get(ref)
	if p.Runtime != RuntimeContainer || p.Image != testImage || len(p.Platforms) != 0 {
		t.Fatalf("%+v", p)
	}
	if _, _, err := d.Open(ref, "linux-x86_64", "x"); !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("open on a container package: %v", err)
	}
}

func TestRefusedPackages(t *testing.T) {
	srvBad := []byte("x")
	mutate := func(f func(dir string)) string {
		dir := programPkg(t, "alpha", "bad")
		f(dir)
		return dir
	}
	rewrite := func(dir string, f func(m map[string]any)) {
		var m map[string]any
		b, _ := os.ReadFile(filepath.Join(dir, "engine.json"))
		json.Unmarshal(b, &m)
		f(m)
		writeManifest(t, dir, m)
	}
	files := func(m map[string]any) []any {
		return m["platforms"].(map[string]any)["linux-x86_64-cuda"].(map[string]any)["files"].([]any)
	}
	cases := []struct {
		name, want string
		dir        string
	}{
		{"bad sha", "sha256", mutate(func(dir string) {
			put(t, dir, "linux-x86_64-cuda/engine-server", []byte("tampered-binary!"))
			rewrite(dir, func(m map[string]any) { files(m)[0].(map[string]any)["size"] = 16 })
		})},
		{"bad size", "bytes", mutate(func(dir string) { put(t, dir, "linux-x86_64-cuda/bin/helper", []byte("longer helper")) })},
		{"missing file", "missing", mutate(func(dir string) { os.Remove(filepath.Join(dir, "linux-x86_64-cuda", "bin", "helper")) })},
		{"unlisted file", "not listed", mutate(func(dir string) { put(t, dir, "linux-x86_64-cuda/extra.so", srvBad) })},
		{"tag not digest", "digest", containerPkg(t, "gamma", "v1", "registry.example/acme/engine:latest")},
		{"short digest", "digest", containerPkg(t, "gamma", "v1", "registry.example/acme/engine@sha256:abc")},
		{"dotdot path", "escapes", mutate(func(dir string) {
			rewrite(dir, func(m map[string]any) { files(m)[1].(map[string]any)["path"] = "../../outside" })
		})},
		{"absolute path", "relative", mutate(func(dir string) {
			rewrite(dir, func(m map[string]any) { files(m)[1].(map[string]any)["path"] = "/etc/passwd" })
		})},
		{"backslash path", "forward slashes", mutate(func(dir string) {
			rewrite(dir, func(m map[string]any) { files(m)[1].(map[string]any)["path"] = `bin\helper` })
		})},
		{"lib outside lib", "lib/", mutate(func(dir string) {
			rewrite(dir, func(m map[string]any) { m["lib"].([]any)[0].(map[string]any)["path"] = "evil.star" })
		})},
		{"bad engine name", "engine name", mutate(func(dir string) { rewrite(dir, func(m map[string]any) { m["engine"] = "Bad Name" }) })},
		{"bad runtime", "runtime", mutate(func(dir string) { rewrite(dir, func(m map[string]any) { m["runtime"] = "vm" }) })},
		{"bad schema", "schema", mutate(func(dir string) { rewrite(dir, func(m map[string]any) { m["schema"] = 2 }) })},
		{"unknown field", "unknown field", mutate(func(dir string) { rewrite(dir, func(m map[string]any) { m["surprise"] = true }) })},
		{"bad mode", "mode", mutate(func(dir string) {
			rewrite(dir, func(m map[string]any) { files(m)[0].(map[string]any)["mode"] = "4755" })
		})},
		{"reserved platform", "reserved", mutate(func(dir string) {
			rewrite(dir, func(m map[string]any) {
				m["platforms"].(map[string]any)["lib"] = m["platforms"].(map[string]any)["linux-x86_64-cuda"]
			})
		})},
		{"no manifest", "engine.json", t.TempDir()},
	}
	if symlinkOK(t) {
		cases = append(cases, struct{ name, want, dir string }{"symlink", "not a regular file", mutate(func(dir string) {
			os.Remove(filepath.Join(dir, "linux-x86_64-cuda", "bin", "helper"))
			os.Symlink(filepath.Join(dir, "engine.json"), filepath.Join(dir, "linux-x86_64-cuda", "bin", "helper"))
		})})
	}
	root := t.TempDir()
	d := Open(root)
	for _, c := range cases {
		_, err := d.Import(c.dir)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want it to mention %q", c.name, err, c.want)
			continue
		}
		if !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrVerify) {
			t.Errorf("%s: %v is neither ErrInvalid nor ErrVerify", c.name, err)
		}
	}
	if len(d.List()) != 0 {
		t.Fatalf("a refused package was stored: %v", d.List())
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Fatalf("a refused import left %d entries in the store", len(ents))
	}
}

func symlinkOK(t *testing.T) bool {
	dir := t.TempDir()
	return os.Symlink(filepath.Join(dir, "a"), filepath.Join(dir, "b")) == nil
}

func TestBrokenPackageOnDiskIsSkippedAndReported(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	if _, err := d.Import(programPkg(t, "alpha", "good")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Import(programPkg(t, "alpha", "rot")); err != nil {
		t.Fatal(err)
	}
	// damage one, add junk beside them, leave an unfinished import
	os.WriteFile(filepath.Join(root, "alpha", "rot", "linux-x86_64-cuda", "engine-server"), []byte("corrupted-bytes"), 0o644)
	os.MkdirAll(filepath.Join(root, "Not Valid", "x"), 0o755)
	os.MkdirAll(filepath.Join(root, stagingPrefix+"123"), 0o755)
	os.MkdirAll(filepath.Join(root, "alpha", "empty"), 0o755)

	d2 := Open(root)
	if l := d2.List(); len(l) != 1 || l[0].Build != "good" {
		t.Fatalf("list %v", l)
	}
	probs := d2.Problems()
	paths := map[string]string{}
	for _, p := range probs {
		paths[p.Path] = p.Reason
	}
	if !strings.Contains(paths["alpha/rot"], "bytes") && !strings.Contains(paths["alpha/rot"], "sha256") {
		t.Fatalf("problems %v", probs)
	}
	if paths["alpha/empty"] == "" || paths["Not Valid"] == "" {
		t.Fatalf("problems %v", probs)
	}
	if _, err := os.Stat(filepath.Join(root, stagingPrefix+"123")); err == nil {
		t.Fatal("unfinished staging folder not cleaned up")
	}
}

func TestOpenRefusesUnknownPlatformFileAndEscape(t *testing.T) {
	d := Open(t.TempDir())
	ref, _ := d.Import(programPkg(t, "alpha", "b1"))
	if _, _, err := d.Open(ref, "windows-arm64", "engine-server"); !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("unknown platform: %v", err)
	}
	for _, p := range []string{"nope", "../engine.json", "bin/../engine-server", "/engine-server", `bin\helper`} {
		if _, _, err := d.Open(ref, "linux-x86_64-cuda", p); !errors.Is(err, ErrNoFile) {
			t.Errorf("path %q: %v", p, err)
		}
	}
	if _, _, err := d.Open(Ref{"alpha", "zzz"}, "linux-x86_64-cuda", "engine-server"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown build: %v", err)
	}
	if _, err := d.ToolPath(ref, "linux-x86_64", "engine-server"); !errors.Is(err, ErrNoFile) {
		t.Fatalf("a program is not a tool: %v", err)
	}
}

func TestOpenDetectsChangeOnDisk(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	ref, _ := d.Import(programPkg(t, "alpha", "b1"))
	rc, _, err := d.Open(ref, "linux-x86_64-cuda", "bin/helper")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	p := filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "bin", "helper")
	os.WriteFile(p, []byte("HELPER"), 0o644) // same size, other bytes
	// a later change: file times are coarse (a kernel tick), and a rewrite
	// within the same tick keeps size and time, which a stamp cannot tell
	// apart (stamp.go); the agents' own sha256 check covers that case
	later := time.Now().Add(2 * time.Second)
	os.Chtimes(p, later, later)
	if _, _, err := d.Open(ref, "linux-x86_64-cuda", "bin/helper"); !errors.Is(err, ErrVerify) {
		t.Fatalf("changed file served: %v", err)
	}
	os.WriteFile(p, []byte("xx"), 0o644)
	if _, _, err := d.Open(ref, "linux-x86_64-cuda", "bin/helper"); !errors.Is(err, ErrVerify) {
		t.Fatalf("resized file served: %v", err)
	}
}

func TestActiveSwitchPersistsAcrossReopen(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	r1, _ := d.Import(programPkg(t, "alpha", "b1"))
	r2, _ := d.Import(programPkg(t, "alpha", "b2"))
	if err := d.SetActive(Ref{"alpha", "nope"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown build: %v", err)
	}
	if a, _ := d.Active("alpha"); a != r1 {
		t.Fatalf("active %v", a)
	}
	if err := d.SetActive(r2); err != nil {
		t.Fatal(err)
	}
	d2 := Open(root)
	if a, ok := d2.Active("alpha"); !ok || a != r2 {
		t.Fatalf("after reopen: %v %v", a, ok)
	}
	// an active build that is gone reads as none
	os.RemoveAll(filepath.Join(root, "alpha", "b2"))
	if _, ok := Open(root).Active("alpha"); ok {
		t.Fatal("active names a build that is not there")
	}
	// a damaged state file is reported, and nothing is active
	os.WriteFile(filepath.Join(root, activeFile), []byte("{"), 0o644)
	d3 := Open(root)
	if _, ok := d3.Active("alpha"); ok || len(d3.Problems()) == 0 {
		t.Fatalf("damaged state: %v", d3.Problems())
	}
	if err := d3.SetActive(r1); err != nil { // and can be set again
		t.Fatal(err)
	}
	if a, ok := Open(root).Active("alpha"); !ok || a != r1 {
		t.Fatalf("repaired: %v %v", a, ok)
	}
}

func TestConcurrentGetDuringImport(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	if _, err := d.Import(programPkg(t, "alpha", "base")); err != nil {
		t.Fatal(err)
	}
	var dirs []string
	var refs []Ref
	for i := 0; i < 6; i++ {
		b := "c" + string(rune('a'+i))
		dirs = append(dirs, programPkg(t, "alpha", b))
		refs = append(refs, Ref{"alpha", b})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errc := make(chan error, 64)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, r := range refs {
					p, ok := d.Get(r)
					if !ok {
						continue
					}
					// whenever a build is visible it is complete and readable
					rc, _, err := d.Open(r, "linux-x86_64-cuda", "engine-server")
					if err != nil {
						errc <- err
						return
					}
					rc.Close()
					if len(p.Platforms["linux-x86_64-cuda"]) != 2 || len(p.Lib) != 1 {
						errc <- errors.New("partial package visible")
						return
					}
				}
				d.List()
				d.Active("alpha")
			}
		}()
	}
	var iw sync.WaitGroup
	for _, dir := range dirs {
		iw.Add(1)
		go func(dir string) {
			defer iw.Done()
			if _, err := d.Import(dir); err != nil {
				errc <- err
			}
		}(dir)
	}
	iw.Wait()
	close(stop)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
	if len(d.List()) != 7 {
		t.Fatalf("list has %d", len(d.List()))
	}
}

func TestRescanSeesChangesOnDisk(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	d.Import(programPkg(t, "alpha", "b1"))
	os.RemoveAll(filepath.Join(root, "alpha", "b1"))
	if probs := d.Rescan(); len(probs) != 0 || len(d.List()) != 0 {
		t.Fatalf("%v %v", probs, d.List())
	}
}

// A full verification at import leaves a stamp; the next open trusts files
// whose size and modification time still match and hashes nothing, and a
// changed file is hashed again and refused.
func TestOpenTrustsStampAndRechecksChanges(t *testing.T) {
	root := t.TempDir()
	before := hashedFiles.Load()
	if _, err := Open(root).Import(programPkg(t, "alpha", "b1")); err != nil {
		t.Fatal(err)
	}
	if n := hashedFiles.Load() - before; n != 3 {
		t.Fatalf("import hashed %d files, want all 3", n)
	}
	if _, err := os.Stat(filepath.Join(root, stampDir, "alpha", "b1.json")); err != nil {
		t.Fatalf("no stamp: %v", err)
	}
	before = hashedFiles.Load()
	d := Open(root)
	if l := d.List(); len(l) != 1 {
		t.Fatalf("list %v problems %v", l, d.Problems())
	}
	if n := hashedFiles.Load() - before; n != 0 {
		t.Fatalf("open hashed %d files, want 0 (stamp trusted)", n)
	}
	// serving trusts the same stamp
	before = hashedFiles.Load()
	rc, _, err := d.Open(Ref{"alpha", "b1"}, "linux-x86_64-cuda", "engine-server")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if _, err := d.ToolPath(Ref{"alpha", "b1"}, "linux-x86_64", "probe-tool"); err != nil {
		t.Fatal(err)
	}

	// same size, other bytes, a new modification time: hashed again and refused
	p := filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "bin", "helper")
	fi, _ := os.Stat(p)
	os.WriteFile(p, []byte("HELPER"), 0o644)
	os.Chtimes(p, fi.ModTime().Add(time.Second), fi.ModTime().Add(time.Second))
	before = hashedFiles.Load()
	d2 := Open(root)
	if len(d2.List()) != 0 || len(d2.Problems()) != 1 || !strings.Contains(d2.Problems()[0].Reason, "sha256") {
		t.Fatalf("changed file trusted: list %v problems %v", d2.List(), d2.Problems())
	}
	if n := hashedFiles.Load() - before; n != 1 {
		t.Fatalf("hashed %d files, want only the changed one", n)
	}
	if _, err := os.Stat(filepath.Join(root, stampDir, "alpha", "b1.json")); err == nil {
		t.Fatal("stamp of a refused package kept")
	}
	// put it back: no stamp now, so everything is hashed once more
	os.WriteFile(p, []byte("helper"), 0o644)
	before = hashedFiles.Load()
	if d3 := Open(root); len(d3.List()) != 1 {
		t.Fatalf("restored package: %v", d3.Problems())
	}
	if n := hashedFiles.Load() - before; n != 3 {
		t.Fatalf("hashed %d, want 3 (full check without a stamp)", n)
	}
}

// A stamp made under another engine.json, or an unreadable one, is not
// trusted.
func TestStampTiedToManifest(t *testing.T) {
	root := t.TempDir()
	Open(root).Import(programPkg(t, "alpha", "b1"))
	sp := filepath.Join(root, stampDir, "alpha", "b1.json")
	b, _ := os.ReadFile(sp)
	var s stampFile
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	s.Manifest = strings.Repeat("0", 64)
	nb, _ := json.Marshal(s)
	os.WriteFile(sp, nb, 0o644)
	before := hashedFiles.Load()
	if d := Open(root); len(d.List()) != 1 {
		t.Fatal(d.Problems())
	}
	if n := hashedFiles.Load() - before; n != 3 {
		t.Fatalf("hashed %d, want 3 (stamp of another engine.json)", n)
	}
	os.WriteFile(sp, []byte("{not json"), 0o644)
	before = hashedFiles.Load()
	if d := Open(root); len(d.List()) != 1 {
		t.Fatal(d.Problems())
	}
	if n := hashedFiles.Load() - before; n != 3 {
		t.Fatalf("hashed %d, want 3 (unreadable stamp)", n)
	}
	// the stamp was rewritten by that full check
	before = hashedFiles.Load()
	Open(root)
	if n := hashedFiles.Load() - before; n != 0 {
		t.Fatalf("hashed %d, want 0", n)
	}
}
