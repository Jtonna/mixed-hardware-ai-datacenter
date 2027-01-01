package enginesets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

const plat = "linux-amd64-cuda"

// store is a fake of Potluck's engine store routes: packages by
// engine/build, each with its files for plat.
type store struct {
	mu       sync.Mutex
	pkgs     map[string]agentproto.EngineManifest
	files    map[string][]byte // engine/build/platform/path -> bytes served
	requests []string
}

func newStore() *store {
	return &store{pkgs: map[string]agentproto.EngineManifest{}, files: map[string][]byte{}}
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// add publishes a program package; served overrides what is sent for a
// path (a corrupted download) while the manifest keeps the real sum.
func (s *store) add(engine, build string, files map[string]string, served map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := agentproto.EngineManifest{Schema: 1, Engine: engine, Build: build, Runtime: agentproto.RuntimeProgram,
		Platforms: map[string]agentproto.EngineFileSet{plat: {}}}
	fs := agentproto.EngineFileSet{}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths) // a stable manifest and fetch order
	for _, p := range paths {
		body := files[p]
		fs.Files = append(fs.Files, agentproto.EngineFile{Path: p, SHA256: sum([]byte(body)), Size: int64(len(body)), Mode: "0755"})
		out := body
		if v, ok := served[p]; ok {
			out = v
		}
		s.files[engine+"/"+build+"/"+plat+"/"+p] = []byte(out)
	}
	m.Platforms[plat] = fs
	s.pkgs[engine+"/"+build] = m
}

func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.URL.Path)
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/pool/engines/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) == 3 && parts[2] == "manifest" {
		m, ok := s.pkgs[parts[0]+"/"+parts[1]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(m)
		return
	}
	if len(parts) == 4 && parts[2] == "files" {
		b, ok := s.files[parts[0]+"/"+parts[1]+"/"+parts[3]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
		return
	}
	http.NotFound(w, r)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

func newTestStore(t *testing.T, srv *httptest.Server, mod func(*Config)) (*Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "programs", "engines")
	c := &clock{t: time.Unix(1_000_000, 0)}
	cfg := Config{Root: root, BaseURL: srv.URL, Platform: func() string { return plat }, Now: c.now}
	if mod != nil {
		mod(&cfg)
	}
	s := New(cfg)
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	return s, root
}

func TestFetchVerifyAndHold(t *testing.T) {
	st := newStore()
	st.add("eng", "b1", map[string]string{"srv": "#!/bin/sh\necho hi\n", "lib/x.so": "lib"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, root := newTestStore(t, srv, nil)
	set, fetched, err := s.Acquire(context.Background(), "eng", "b1", 0)
	if err != nil || !fetched {
		t.Fatalf("fetched %v, %v", fetched, err)
	}
	p, ok := set.Program("srv")
	if !ok || !strings.HasPrefix(p, filepath.Join(root, "eng", "b1")) {
		t.Fatalf("%q %v", p, ok)
	}
	if b, _ := os.ReadFile(p); string(b) != "#!/bin/sh\necho hi\n" {
		t.Fatal(string(b))
	}
	if _, ok := set.Program("nope"); ok {
		t.Fatal("a file outside the set")
	}
	if got := s.Sets(); len(got) != 1 || got[0].Engine != "eng" || got[0].Bytes != int64(len("#!/bin/sh\necho hi\n")+3) {
		t.Fatalf("%+v", got)
	}
	if !s.InUse("eng", "b1") {
		t.Fatal("in use after Acquire")
	}
	s.Release("eng", "b1")
	if s.InUse("eng", "b1") {
		t.Fatal("released")
	}
	// Held: a second Acquire fetches nothing.
	n := len(st.requests)
	if _, fetched, err := s.Acquire(context.Background(), "eng", "b1", 0); err != nil || fetched || len(st.requests) != n {
		t.Fatalf("refetched: %v %v %v", fetched, err, st.requests[n:])
	}
	// A new agent process finds it again.
	s2 := New(Config{Root: root, BaseURL: srv.URL, Platform: func() string { return plat }})
	if err := s2.Prepare(); err != nil || len(s2.Sets()) != 1 || !s2.Hold("eng", "b1") {
		t.Fatalf("prepare: %v %+v", err, s2.Sets())
	}
}

func TestFetchVerificationFailureRefusesTheWholeSet(t *testing.T) {
	st := newStore()
	st.add("eng", "bad", map[string]string{"a": "good bytes", "b": "also good"}, map[string]string{"b": "tampered"})
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, root := newTestStore(t, srv, nil)
	_, fetched, err := s.Acquire(context.Background(), "eng", "bad", 0)
	if !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "b:") || !fetched {
		t.Fatalf("fetched %v, %v", fetched, err)
	}
	if _, err := os.Stat(filepath.Join(root, "eng", "bad")); !os.IsNotExist(err) {
		t.Fatal("a set that failed is not kept")
	}
	if _, err := os.Stat(filepath.Join(root, "eng", "bad.part")); !os.IsNotExist(err) {
		t.Fatal("the .part folder is removed")
	}
	if len(s.Sets()) != 0 {
		t.Fatal(s.Sets())
	}
	// Unknown package, bad names, a manifest naming another build.
	if _, _, err := s.Acquire(context.Background(), "eng", "missing", 0); !errors.Is(err, ErrNotHeld) {
		t.Fatal(err)
	}
	if _, _, err := s.Acquire(context.Background(), "../x", "b", 0); !errors.Is(err, ErrNotHeld) {
		t.Fatal(err)
	}
	st.mu.Lock()
	m := st.pkgs["eng/bad"]
	m.Build = "other"
	st.pkgs["eng/liar"] = m
	st.mu.Unlock()
	if _, _, err := s.Acquire(context.Background(), "eng", "liar", 0); !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "names") {
		t.Fatal(err)
	}
}

func TestNoFilesForPlatform(t *testing.T) {
	st := newStore()
	st.add("eng", "b1", map[string]string{"a": "x"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, _ := newTestStore(t, srv, func(c *Config) { c.Platform = func() string { return "linux-arm64-vulkan" } })
	if _, _, err := s.Acquire(context.Background(), "eng", "b1", 0); !errors.Is(err, ErrNoPlatform) {
		t.Fatal(err)
	}
}

func TestContainerPackage(t *testing.T) {
	st := newStore()
	img := "registry.example/vllm/vllm-openai@sha256:" + strings.Repeat("ab", 32)
	st.pkgs["vl/c1"] = agentproto.EngineManifest{Schema: 1, Engine: "vl", Build: "c1", Runtime: agentproto.RuntimeContainer,
		Image: &agentproto.EngineImage{Ref: img}}
	st.pkgs["vl/tag"] = agentproto.EngineManifest{Schema: 1, Engine: "vl", Build: "tag", Runtime: agentproto.RuntimeContainer,
		Image: &agentproto.EngineImage{Ref: "registry.example/vllm/vllm-openai:latest"}}
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, _ := newTestStore(t, srv, nil)
	set, _, err := s.Acquire(context.Background(), "vl", "c1", 0)
	if err != nil || set.Image != img || set.Runtime != agentproto.RuntimeContainer || set.Bytes != 0 {
		t.Fatalf("%+v %v", set, err)
	}
	if _, _, err := s.Acquire(context.Background(), "vl", "tag", 0); !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "digest") {
		t.Fatal(err)
	}
}

func TestLRUUnderBudgetNeverEvictsInUse(t *testing.T) {
	st := newStore()
	body := strings.Repeat("x", 400)
	for _, b := range []string{"b1", "b2", "b3", "b4"} {
		st.add("eng", b, map[string]string{"p": body + b}, nil)
	}
	st.add("big", "b1", map[string]string{"p": strings.Repeat("y", 2000)}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, root := newTestStore(t, srv, func(c *Config) { c.BudgetBytes = 1000 }) // two sets of 402 bytes fit
	ctx := context.Background()
	mustAcquire := func(b string) {
		t.Helper()
		if _, _, err := s.Acquire(ctx, "eng", b, 0); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
	}
	mustAcquire("b1") // in use, kept
	mustAcquire("b2")
	s.Release("eng", "b2")
	mustAcquire("b3") // evicts b2, the least recently used set not in use
	if names(s) != "eng/b1,eng/b3" {
		t.Fatal(names(s))
	}
	if _, err := os.Stat(filepath.Join(root, "eng", "b2")); !os.IsNotExist(err) {
		t.Fatal("b2 still on disk")
	}
	// b1 and b3 both in use: b4 does not fit and nothing in use is evicted.
	if _, _, err := s.Acquire(ctx, "eng", "b4", 0); !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "in use") {
		t.Fatal(err)
	}
	if names(s) != "eng/b1,eng/b3" {
		t.Fatal(names(s))
	}
	// Released: b1 was used least recently and goes.
	s.Release("eng", "b1")
	s.Release("eng", "b3")
	mustAcquire("b4")
	if names(s) != "eng/b3,eng/b4" {
		t.Fatal(names(s))
	}
	// A set larger than the budget is refused.
	if _, _, err := s.Acquire(ctx, "big", "b1", 0); !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "budget") {
		t.Fatal(err)
	}
}

func names(s *Store) string {
	var out []string
	for _, x := range s.Sets() {
		out = append(out, x.Engine+"/"+x.Build)
	}
	return strings.Join(out, ",")
}

func TestRAMOnlyFreeMemoryCheck(t *testing.T) {
	st := newStore()
	st.add("eng", "b1", map[string]string{"p": strings.Repeat("z", 3<<20)}, nil) // 3 MiB
	srv := httptest.NewServer(st)
	defer srv.Close()
	avail := int64(1000 + 3 + 100)
	s, _ := newTestStore(t, srv, func(c *Config) {
		c.RAMOnly, c.FloorMiB = true, 1000
		c.MemAvailableMiB = func() (int64, error) { return avail, nil }
	})
	// The launch's own 101 MiB would leave 999 MiB: below the floor.
	if _, _, err := s.Acquire(context.Background(), "eng", "b1", 101); !errors.Is(err, ErrNotHeld) || !strings.Contains(err.Error(), "floor") {
		t.Fatal(err)
	}
	if len(st.requests) != 1 {
		t.Fatalf("files fetched before the check: %v", st.requests)
	}
	if _, _, err := s.Acquire(context.Background(), "eng", "b1", 100); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareDropsPartAndCorruptSets(t *testing.T) {
	st := newStore()
	st.add("eng", "b1", map[string]string{"p": "payload"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, root := newTestStore(t, srv, nil)
	set, _, err := s.Acquire(context.Background(), "eng", "b1", 0)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "eng", "b2.part", "files"), 0o755)
	p, _ := set.Program("p")
	os.WriteFile(p, []byte("changed"), 0o755)
	s2 := New(Config{Root: root, BaseURL: srv.URL, Platform: func() string { return plat }})
	if err := s2.Prepare(); err != nil {
		t.Fatal(err)
	}
	if len(s2.Sets()) != 0 {
		t.Fatalf("a set that no longer verifies is dropped: %+v", s2.Sets())
	}
	for _, d := range []string{"b1", "b2.part"} {
		if _, err := os.Stat(filepath.Join(root, "eng", d)); !os.IsNotExist(err) {
			t.Fatalf("%s kept", d)
		}
	}
}

// EvictIdle (the engines folder is in RAM): a set goes as soon as its last
// launch releases it, not while another still uses it, and at start every
// set no re-adopted launch holds goes.
func TestEvictIdle(t *testing.T) {
	st := newStore()
	st.add("eng", "b1", map[string]string{"srv": "server"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, root := newTestStore(t, srv, func(c *Config) { c.EvictIdle = true })
	dir := filepath.Join(root, "eng", "b1")
	if _, _, err := s.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal(err)
	}
	s.Release("eng", "b1")
	if _, err := os.Stat(dir); err != nil || len(s.Sets()) != 1 {
		t.Fatal("removed while still in use:", err)
	}
	s.Release("eng", "b1")
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(s.Sets()) != 0 {
		t.Fatal("an idle set stays in RAM:", err)
	}
	// Fetched again for the next launch.
	if _, _, err := s.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal(err)
	}
	s.Release("eng", "b1")

	// Without EvictIdle (a disk store) a released set stays.
	d, droot := newTestStore(t, srv, nil)
	d.Acquire(context.Background(), "eng", "b1", 0)
	d.Release("eng", "b1")
	if _, err := os.Stat(filepath.Join(droot, "eng", "b1")); err != nil {
		t.Fatal("a disk store keeps its sets:", err)
	}
}

// A launch re-adopted before Prepare holds its set (Hold reads it from
// disk), so Prepare keeps it in use; with EvictIdle the other sets go.
func TestHoldBeforePrepare(t *testing.T) {
	st := newStore()
	st.add("eng", "b1", map[string]string{"srv": "server"}, nil)
	st.add("eng", "b2", map[string]string{"srv": "server two"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	first, root := newTestStore(t, srv, nil)
	for _, b := range []string{"b1", "b2"} {
		if _, _, err := first.Acquire(context.Background(), "eng", b, 0); err != nil {
			t.Fatal(err)
		}
	}
	// The agent restarts: a new store on the same folder, Hold before Prepare.
	s := New(Config{Root: root, BaseURL: srv.URL, Platform: func() string { return plat }, EvictIdle: true})
	if !s.Hold("eng", "b1") {
		t.Fatal("a set on disk is held before Prepare")
	}
	if s.Hold("eng", "nope") {
		t.Fatal("no such set")
	}
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	if !s.InUse("eng", "b1") {
		t.Fatal("Prepare forgot the hold")
	}
	if _, err := os.Stat(filepath.Join(root, "eng", "b2")); !os.IsNotExist(err) {
		t.Fatal("an idle set survives the start of a RAM store:", err)
	}
	if _, err := os.Stat(filepath.Join(root, "eng", "b1", "files", "srv")); err != nil {
		t.Fatal("the held set was removed:", err)
	}
}
