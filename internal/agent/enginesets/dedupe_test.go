//go:build linux

package enginesets

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/programs"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// release is a release program folder beside the engines folder, as the
// agent lays them out: <programs>/<release>/ and <programs>/engines/.
type release struct {
	dir  string
	sums map[string]string // path -> sha256
}

func newRelease(t *testing.T, programsRoot string, files map[string]string, mode os.FileMode) *release {
	t.Helper()
	r := &release{dir: filepath.Join(programsRoot, "0.1.13"), sums: map[string]string{}}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		p := filepath.Join(r.dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		r.sums[p] = sum([]byte(body))
	}
	return r
}

func (r *release) shared() map[string]string { return r.sums }

// dedupeStore is a Store with Dedupe on whose engines folder sits beside the
// release folder r under programsRoot.
func dedupeStore(t *testing.T, srv *httptest.Server, programsRoot string, shared func() map[string]string, mod func(*Config)) *Store {
	t.Helper()
	cfg := Config{Root: filepath.Join(programsRoot, "engines"), BaseURL: srv.URL, Platform: func() string { return plat },
		Dedupe: true, Shared: shared}
	if mod != nil {
		mod(&cfg)
	}
	s := New(cfg)
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	return s
}

func stat(t *testing.T, p string) *syscall.Stat_t {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t)
}

func fileRequests(st *store) []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []string
	for _, r := range st.requests {
		if strings.Contains(r, "/files/") {
			out = append(out, r[strings.LastIndex(r, "/")+1:])
		}
	}
	return out
}

func mustAcquire(t *testing.T, s *Store, engine, build string) Set {
	t.Helper()
	set, _, err := s.Acquire(context.Background(), engine, build, 0)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// A file identical to a release program is a hard link to it and is not
// fetched; a different file is fetched; the set verifies, also after a
// restart; the heartbeat still reports the manifest's bytes.
func TestDedupeLinksIdenticalFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"rpc-server": "the rpc-server bytes"}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes", "lib/own.so": "not in the release"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, rel.shared, nil)
	set := mustAcquire(t, s, "llama", "b1")

	prog := filepath.Join(rel.dir, "rpc-server")
	linked, _ := set.Program("rpc-server")
	own, _ := set.Program("lib/own.so")
	if a, b := stat(t, prog), stat(t, linked); a.Ino != b.Ino || a.Dev != b.Dev || b.Nlink != 2 {
		t.Fatalf("not one file: inodes %d %d, links %d", a.Ino, b.Ino, b.Nlink)
	}
	if n := stat(t, own).Nlink; n != 1 {
		t.Fatalf("own file has %d links", n)
	}
	if got := fileRequests(st); len(got) != 1 || got[0] != "own.so" {
		t.Fatalf("fetched %v, want only own.so", got)
	}
	if fi, _ := os.Stat(linked); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if got := s.Sets(); len(got) != 1 || got[0].Bytes != int64(len("the rpc-server bytes")+len("not in the release")) {
		t.Fatalf("%+v", got)
	}
	// The set's own check, as at an agent start.
	if _, _, err := s.verifyHeld("llama", "b1", plat); err != nil {
		t.Fatal(err)
	}
	s2 := dedupeStore(t, srv, root, rel.shared, nil)
	if len(s2.Sets()) != 1 {
		t.Fatalf("not held after a restart: %+v", s2.Sets())
	}
}

// A file of another held set is a source too: the two sets share it.
func TestDedupeLinksBetweenSets(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	st := newStore()
	st.add("llama", "b1", map[string]string{"lib/shared.so": "shared library"}, nil)
	st.add("llama", "b2", map[string]string{"lib/shared.so": "shared library", "srv": "b2 only"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, nil, nil)
	a := mustAcquire(t, s, "llama", "b1")
	b := mustAcquire(t, s, "llama", "b2")
	pa, _ := a.Program("lib/shared.so")
	pb, _ := b.Program("lib/shared.so")
	if stat(t, pa).Ino != stat(t, pb).Ino || stat(t, pb).Nlink != 2 {
		t.Fatal("the sets do not share the file")
	}
	if got := fileRequests(st); strings.Join(got, ",") != "shared.so,srv" {
		t.Fatalf("fetched %v", got)
	}
}

// Deleting one of two sets that share a file, or replacing it (deleted and
// fetched again), leaves the other's file byte-identical: link count first,
// then sha256.
func TestDedupeDeleteOrReplaceOneSetLeavesTheOther(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	const lib = "shared library"
	st := newStore()
	st.add("llama", "b1", map[string]string{"lib/shared.so": lib}, nil)
	st.add("llama", "b2", map[string]string{"lib/shared.so": lib}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, nil, func(c *Config) { c.EvictIdle = true })
	a := mustAcquire(t, s, "llama", "b1")
	b := mustAcquire(t, s, "llama", "b2")
	pa, _ := a.Program("lib/shared.so")
	pb, _ := b.Program("lib/shared.so")
	intact := func(p string, links uint64) {
		t.Helper()
		if n := stat(t, p).Nlink; n != links {
			t.Fatalf("%s: %d links, want %d", p, n, links)
		}
		if got, _, err := hashFile(p); err != nil || got != sum([]byte(lib)) {
			t.Fatalf("%s: sha256 %s %v", p, got, err)
		}
	}
	intact(pb, 2)
	s.Release("llama", "b1") // deleted (in RAM, idle)
	if _, err := os.Stat(pa); !os.IsNotExist(err) {
		t.Fatal("b1 still on disk")
	}
	intact(pb, 1)
	a = mustAcquire(t, s, "llama", "b1") // replaced: fetched again, linked to b2
	pa, _ = a.Program("lib/shared.so")
	intact(pa, 2)
	intact(pb, 2)
	s.Release("llama", "b2")
	intact(pa, 1)
}

// A source whose mode differs from the manifest's is not linked (a link
// shares the mode, and nothing chmods a linked file): the file is fetched.
func TestDedupeModeMismatchFetches(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"data.bin": "same bytes"}, 0o755)
	st := newStore()
	st.add("eng", "b1", map[string]string{"data.bin": "same bytes"}, nil)
	m := st.pkgs["eng/b1"]
	m.Platforms[plat].Files[0].Mode = "0644"
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, rel.shared, nil)
	set := mustAcquire(t, s, "eng", "b1")
	p, _ := set.Program("data.bin")
	if stat(t, p).Nlink != 1 {
		t.Fatal("linked across modes")
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
		t.Fatalf("set file mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(filepath.Join(rel.dir, "data.bin")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("program mode changed: %v", fi.Mode())
	}
	if len(fileRequests(st)) != 1 {
		t.Fatal("not fetched")
	}
}

// A source whose bytes changed after it was verified is not used: the link
// is checked like a fetched file, removed, and the file fetched.
func TestDedupeChangedSourceFetches(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"rpc-server": "the rpc-server bytes"}, 0o755)
	prog := filepath.Join(rel.dir, "rpc-server")
	os.WriteFile(prog, []byte("THE RPC-SERVER BYTES"), 0o755) // same size, other bytes
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, rel.shared, nil)
	set := mustAcquire(t, s, "llama", "b1")
	p, _ := set.Program("rpc-server")
	if b, _ := os.ReadFile(p); string(b) != "the rpc-server bytes" || stat(t, p).Nlink != 1 || stat(t, prog).Nlink != 1 {
		t.Fatalf("%q", b)
	}
}

// A link that fails (another filesystem) falls back to the fetch, with one
// debug line.
func TestDedupeLinkErrorFallsBack(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"rpc-server": "the rpc-server bytes"}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	var logs bytes.Buffer
	s := dedupeStore(t, srv, root, rel.shared, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	s.link = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	set := mustAcquire(t, s, "llama", "b1")
	p, _ := set.Program("rpc-server")
	if stat(t, p).Nlink != 1 || len(fileRequests(st)) != 1 {
		t.Fatal("not fetched")
	}
	if n := strings.Count(logs.String(), "engine set file not linked"); n != 1 || !strings.Contains(logs.String(), "level=DEBUG") {
		t.Fatalf("%d lines:\n%s", n, logs.String())
	}
}

// The budget rule: a file counts once however many sets name it, and not
// at all while a release program also holds it.
func TestDedupeBudgetCountsLinkedBytesOnce(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	big := strings.Repeat("p", 600)
	rel := newRelease(t, root, map[string]string{"llama-server": big}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"llama-server": big}, nil)
	st.add("llama", "b2", map[string]string{"llama-server": big}, nil)
	st.add("own", "b1", map[string]string{"x": strings.Repeat("o", 450)}, nil)
	st.add("pair", "b1", map[string]string{"y": strings.Repeat("q", 300)}, nil)
	st.add("pair", "b2", map[string]string{"y": strings.Repeat("q", 300)}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	ctx := context.Background()

	// Without dedupe a 600-byte set does not fit a 500-byte budget.
	off := dedupeStore(t, srv, filepath.Join(t.TempDir(), "programs"), rel.shared, func(c *Config) { c.Dedupe, c.BudgetBytes = false, 500 })
	if _, _, err := off.Acquire(ctx, "llama", "b1", 0); !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "budget") {
		t.Fatal(err)
	}

	s := dedupeStore(t, srv, root, rel.shared, func(c *Config) { c.BudgetBytes = 500 })
	mustAcquire(t, s, "llama", "b1") // all linked to the program: 0 bytes
	mustAcquire(t, s, "llama", "b2") // the same: 0 bytes
	mustAcquire(t, s, "own", "b1")   // 450 of 500
	s.mu.Lock()
	used := s.heldBytesLocked(nil)
	s.mu.Unlock()
	if used != 450 {
		t.Fatalf("budget use %d, want 450", used)
	}
	if names(s) != "llama/b1,llama/b2,own/b1" {
		t.Fatal(names(s))
	}

	// Two sets sharing one 300-byte file: 300 once, beside nothing else.
	s2 := dedupeStore(t, srv, filepath.Join(t.TempDir(), "programs"), nil, func(c *Config) { c.BudgetBytes = 500 })
	mustAcquire(t, s2, "pair", "b1")
	mustAcquire(t, s2, "pair", "b2") // 300+300 would not fit
	s2.mu.Lock()
	used = s2.heldBytesLocked(nil)
	s2.mu.Unlock()
	if used != 300 {
		t.Fatalf("budget use %d, want 300", used)
	}
}

// Evicting a set removes its names only: the release program it linked to
// stays, with its bytes and mode, and runs.
func TestDedupeEvictionKeepsTheProgram(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	script := "#!/bin/sh\necho still here\n"
	rel := newRelease(t, root, map[string]string{"rpc-server": script}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": script}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, rel.shared, func(c *Config) { c.EvictIdle = true })
	mustAcquire(t, s, "llama", "b1")
	s.Release("llama", "b1") // in RAM: removed at once
	if _, err := os.Stat(filepath.Join(root, "engines", "llama", "b1")); !os.IsNotExist(err) {
		t.Fatal("set still on disk")
	}
	prog := filepath.Join(rel.dir, "rpc-server")
	if b, _ := os.ReadFile(prog); string(b) != script || stat(t, prog).Nlink != 1 {
		t.Fatalf("program %q, links %d", b, stat(t, prog).Nlink)
	}
	if got, _, _ := hashFile(prog); got != rel.sums[prog] {
		t.Fatalf("program sha256 %s", got)
	}
	if fi, _ := os.Stat(prog); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if out, err := runProgram(prog); err != nil || out != "still here\n" {
		t.Fatalf("%q %v", out, err)
	}
}

// A programs refresh (programs.Manager.Sync with a new sum) writes the new
// program under the old name by rename: a set linked to the old program
// keeps its bytes.
func TestDedupeProgramsRefreshLeavesTheSet(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	oldBytes, newBytes := "rpc-server build one", "rpc-server build two!"
	var mu sync.Mutex
	served := map[string]string{"/api/pool/programs/0.1.13/" + plat + "/rpc-server": oldBytes}
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": oldBytes}, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, ok := served[r.URL.Path]
		mu.Unlock()
		if ok {
			w.Write([]byte(b))
			return
		}
		st.ServeHTTP(w, r)
	}))
	defer srv.Close()
	mgr := programs.New(programs.Config{Root: root, Release: "0.1.13", BaseURL: srv.URL, RetryWait: 1})
	if _, err := mgr.Prepare(); err != nil {
		t.Fatal(err)
	}
	entry := func(body string) []agentproto.ProgramEntry {
		return []agentproto.ProgramEntry{{Name: "rpc-server", Path: "/api/pool/programs/0.1.13/" + plat + "/rpc-server",
			SHA256: sum([]byte(body)), Bytes: int64(len(body))}}
	}
	if err := mgr.Sync(context.Background(), entry(oldBytes), nil); err != nil {
		t.Fatal(err)
	}
	s := dedupeStore(t, srv, root, mgr.VerifiedFiles, nil)
	set := mustAcquire(t, s, "llama", "b1")
	p, _ := set.Program("rpc-server")
	if stat(t, p).Nlink != 2 {
		t.Fatal("not linked to the program")
	}
	mu.Lock()
	served["/api/pool/programs/0.1.13/"+plat+"/rpc-server"] = newBytes
	mu.Unlock()
	if err := mgr.Sync(context.Background(), entry(newBytes), nil); err != nil {
		t.Fatal(err)
	}
	prog, _ := mgr.Path("rpc-server")
	if b, _ := os.ReadFile(prog); string(b) != newBytes {
		t.Fatalf("program %q", b)
	}
	if b, _ := os.ReadFile(p); string(b) != oldBytes || stat(t, p).Nlink != 1 {
		t.Fatalf("set file %q, links %d", b, stat(t, p).Nlink)
	}
	if got, _, _ := hashFile(p); got != sum([]byte(oldBytes)) {
		t.Fatalf("set file sha256 %s", got)
	}
	if _, _, err := s.verifyHeld("llama", "b1", plat); err != nil {
		t.Fatal(err)
	}
}

// Golden: where dedupe does not apply (no identical file, a link error such
// as another filesystem, the switch off) the set on disk and the requests
// are exactly those of this branch's copy path with dedupe off and nothing
// to share. That is a comparison within this branch, not against main; that
// the dedupe-off path behaves as main's did is what the unchanged existing
// tests of this package show.
func TestDedupeCopyPathUnchanged(t *testing.T) {
	files := map[string]string{"rpc-server": "the rpc-server bytes", "lib/own.so": "own library"}
	run := func(dedupe bool, release map[string]string, linkErr bool) string {
		t.Helper()
		st := newStore()
		st.add("llama", "b1", files, nil)
		srv := httptest.NewServer(st)
		defer srv.Close()
		root := filepath.Join(t.TempDir(), "programs")
		rel := newRelease(t, root, release, 0o755)
		s := dedupeStore(t, srv, root, rel.shared, func(c *Config) { c.Dedupe = dedupe })
		if linkErr {
			s.link = func(o, n string) error { return &os.LinkError{Op: "link", Old: o, New: n, Err: syscall.EXDEV} }
		}
		set := mustAcquire(t, s, "llama", "b1")
		var out []string
		filepath.Walk(filepath.Dir(set.Dir), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(filepath.Dir(set.Dir), p)
			h, n, _ := hashFile(p)
			out = append(out, rel+" "+fi.Mode().String()+" "+h+" "+strconv.FormatInt(n, 10)+" links="+strconv.FormatUint(uint64(stat(t, p).Nlink), 10))
			return nil
		})
		got := s.Sets()
		return strings.Join(out, "\n") + "\nrequests=" + strings.Join(st.requests, ",") + "\n" + strconv.FormatInt(got[0].Bytes, 10)
	}
	golden := run(false, nil, false)
	for _, c := range []struct {
		name    string
		dedupe  bool
		release map[string]string
		linkErr bool
	}{
		{"no identical file", true, map[string]string{"rpc-server": "other rpc-server bytes"}, false},
		{"link error", true, map[string]string{"rpc-server": "the rpc-server bytes"}, true},
		{"switch off", false, map[string]string{"rpc-server": "the rpc-server bytes"}, false},
	} {
		if got := run(c.dedupe, c.release, c.linkErr); got != golden {
			t.Errorf("%s:\n%s\nwant (copy path):\n%s", c.name, got, golden)
		}
	}
	if !strings.Contains(golden, "links=1") || strings.Contains(golden, "links=2") {
		t.Fatal(golden)
	}
}

// With Dedupe off nothing is linked, even with sources at hand.
func TestDedupeOffCopies(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"rpc-server": "the rpc-server bytes"}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, rel.shared, func(c *Config) { c.Dedupe = false })
	set := mustAcquire(t, s, "llama", "b1")
	p, _ := set.Program("rpc-server")
	if stat(t, p).Nlink != 1 || len(fileRequests(st)) != 1 {
		t.Fatal("linked with dedupe off")
	}
}

// Real filesystems (the container gate mounts two tmpfs): the bytes a set
// takes from the tmpfs are only its files that differ from the release
// programs; across two tmpfs mounts link(2) fails with EXDEV and the set is
// fetched and verified.
func TestDedupeOnTmpfs(t *testing.T) {
	a, b := os.Getenv("PLK_TMPFS_A"), os.Getenv("PLK_TMPFS_B")
	if a == "" || b == "" {
		t.Skip("PLK_TMPFS_A and PLK_TMPFS_B (two tmpfs mounts) not set")
	}
	const progMiB, ownMiB = 16, 1
	prog := randomString(t, progMiB<<20)
	own := randomString(t, ownMiB<<20)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": prog, "lib/own.so": own}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()

	measure := func(dedupe bool) int64 {
		root := filepath.Join(a, t.Name(), map[bool]string{true: "on", false: "off"}[dedupe], "programs")
		t.Cleanup(func() { os.RemoveAll(filepath.Dir(root)) })
		rel := newRelease(t, root, map[string]string{"rpc-server": prog}, 0o755)
		s := dedupeStore(t, srv, root, rel.shared, func(c *Config) { c.Dedupe = dedupe })
		before := usedBytes(t, a)
		mustAcquire(t, s, "llama", "b1")
		after := usedBytes(t, a)
		t.Logf("dedupe %v: the set took %d bytes of the tmpfs", dedupe, after-before)
		return after - before
	}
	on, off := measure(true), measure(false)
	if on < ownMiB<<20 || on > ownMiB<<20+256<<10 {
		t.Fatalf("dedupe on: %d bytes, want %d plus at most 256 KiB", on, ownMiB<<20)
	}
	if off < (progMiB+ownMiB)<<20 {
		t.Fatalf("dedupe off: %d bytes, want at least %d", off, (progMiB+ownMiB)<<20)
	}

	// Release programs on another tmpfs: EXDEV, fetched and verified.
	rel := newRelease(t, filepath.Join(b, t.Name(), "programs"), map[string]string{"rpc-server": prog}, 0o755)
	t.Cleanup(func() { os.RemoveAll(filepath.Join(b, t.Name())) })
	if err := os.Link(filepath.Join(rel.dir, "rpc-server"), filepath.Join(a, "probe-link")); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("want EXDEV across the mounts, got %v", err)
	}
	root := filepath.Join(a, t.Name(), "exdev", "programs")
	s := dedupeStore(t, srv, root, rel.shared, nil)
	set := mustAcquire(t, s, "llama", "b1")
	p, _ := set.Program("rpc-server")
	if stat(t, p).Nlink != 1 {
		t.Fatal("linked across filesystems?")
	}
	if _, _, err := s.verifyHeld("llama", "b1", plat); err != nil {
		t.Fatal(err)
	}
}

func usedBytes(t *testing.T, mount string) int64 {
	t.Helper()
	var fs syscall.Statfs_t
	if err := syscall.Statfs(mount, &fs); err != nil {
		t.Fatal(err)
	}
	return int64(fs.Blocks-fs.Bfree) * fs.Bsize
}

func randomString(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func runProgram(p string) (string, error) {
	var out bytes.Buffer
	cmd := exec.Command(p)
	cmd.Stdout = &out
	err := cmd.Run()
	return out.String(), err
}

// A fetch never writes into a file that exists: were a link left in the
// .part folder (its removal failed), fetching over it fails and the file it
// shares stays byte-identical.
func TestFetchNeverWritesIntoAnExistingFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"rpc-server": "the release bytes"}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "other bytes"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, nil, nil)
	part := filepath.Join(root, "engines", "llama", "b1.part")
	dst := filepath.Join(part, filesDir, "rpc-server")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	prog := filepath.Join(rel.dir, "rpc-server")
	if err := os.Link(prog, dst); err != nil {
		t.Fatal(err)
	}
	f := st.pkgs["llama/b1"].Platforms[plat].Files[0]
	if err := s.fetchFile(context.Background(), "llama", "b1", plat, part, f); err == nil {
		t.Fatal("fetched over an existing file")
	}
	if got, _, _ := hashFile(prog); got != rel.sums[prog] {
		t.Fatal("the release program changed")
	}
}
