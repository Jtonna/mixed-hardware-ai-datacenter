package enginesets

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// restarted is a store folder with the set eng/b1 on disk, as an agent start
// finds it: the platform is not known until register sets it.
type restarted struct {
	t    *testing.T
	st   *store
	srv  *httptest.Server
	root string
	cur  string
	logs bytes.Buffer
}

func newRestarted(t *testing.T) *restarted {
	r := &restarted{t: t, st: newStore()}
	r.st.add("eng", "b1", map[string]string{"srv": "server", "lib/x.so": "lib"}, nil)
	r.srv = httptest.NewServer(r.st)
	t.Cleanup(r.srv.Close)
	first, root := newTestStore(t, r.srv, nil)
	if _, _, err := first.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal(err)
	}
	r.root = root
	r.st.requests = nil
	return r
}

func (r *restarted) store(mod func(*Config)) *Store {
	cfg := Config{Root: r.root, BaseURL: r.srv.URL, Platform: func() string { return r.cur },
		Logger: slog.New(slog.NewTextHandler(&r.logs, nil))}
	if mod != nil {
		mod(&cfg)
	}
	return New(cfg)
}

func (r *restarted) prepare(s *Store) {
	r.t.Helper()
	if err := s.Prepare(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *restarted) onDisk() bool {
	_, err := os.Stat(filepath.Join(r.root, "eng", "b1", "files", "srv"))
	return err == nil
}

func (r *restarted) acquireWithoutFetch(s *Store) {
	r.t.Helper()
	set, _, err := s.Acquire(context.Background(), "eng", "b1", 0)
	if err != nil || len(r.st.requests) != 0 {
		r.t.Fatalf("a held set is not fetched again: %v %v", err, r.st.requests)
	}
	if p, ok := set.Program("srv"); !ok || !strings.HasPrefix(p, r.root) {
		r.t.Fatalf("%q %v", p, ok)
	}
}

func (r *restarted) platformFile() string { return filepath.Join(r.root, "eng", "b1", PlatformFile) }

// An agent start: the sets are read before the node is registered, so
// before its platform is known. They stay, and are not fetched again.
func TestStoredSetSurvivesTheAgentStart(t *testing.T) {
	r := newRestarted(t)
	if b, _ := os.ReadFile(r.platformFile()); strings.TrimSpace(string(b)) != plat {
		t.Fatalf("stored platform %q", b)
	}
	s := r.store(nil)
	r.prepare(s)
	if !r.onDisk() {
		t.Fatal("dropped at start")
	}
	if len(s.Sets()) != 1 {
		t.Fatal("a set not checked yet is reported: the node holds it")
	}
	r.cur = plat
	s.CheckPlatform()
	if got := s.Sets(); len(got) != 1 || got[0].Bytes != int64(len("serverlib")) {
		t.Fatalf("%+v", got)
	}
	r.acquireWithoutFetch(s)
	if strings.Contains(r.logs.String(), "dropped") {
		t.Fatal(r.logs.String())
	}
}

// A launch that comes before CheckPlatform checks its own set.
func TestStoredSetCheckedByTheFirstLaunch(t *testing.T) {
	r := newRestarted(t)
	s := r.store(nil)
	r.prepare(s)
	r.cur = plat
	r.acquireWithoutFetch(s)
	if len(s.Sets()) != 1 || !s.InUse("eng", "b1") {
		t.Fatal("held and in use")
	}
	// One that does not verify is fetched, never run.
	s.Release("eng", "b1")
	os.WriteFile(filepath.Join(r.root, "eng", "b1", "files", "srv"), []byte("zerver"), 0o755)
	r.cur = ""
	s = r.store(nil)
	r.prepare(s)
	r.cur = plat
	set, _, err := s.Acquire(context.Background(), "eng", "b1", 0)
	if err != nil || len(r.st.requests) == 0 {
		t.Fatalf("%v %v", err, r.st.requests)
	}
	p, _ := set.Program("srv")
	if b, _ := os.ReadFile(p); string(b) != "server" {
		t.Fatalf("%q", b)
	}
}

func TestStoredSetForAnotherPlatformDropped(t *testing.T) {
	for _, old := range []bool{false, true} {
		r := newRestarted(t)
		if old {
			os.Remove(r.platformFile())
		}
		s := r.store(nil)
		r.prepare(s)
		if !r.onDisk() {
			t.Fatal("dropped before the platform is known")
		}
		r.cur = "linux-arm64-vulkan"
		s.CheckPlatform()
		if r.onDisk() || len(s.Sets()) != 0 {
			t.Fatalf("old format %v: a set for another platform is kept", old)
		}
		if _, _, err := s.Acquire(context.Background(), "eng", "b1", 0); !errors.Is(err, ErrNoPlatform) {
			t.Fatal(err)
		}
	}
}

// A set stored before the platform was: kept at start, checked once the
// platform is known, and its platform stored then.
func TestOldFormatSetKeptThenChecked(t *testing.T) {
	r := newRestarted(t)
	os.Remove(r.platformFile())
	s := r.store(nil)
	r.prepare(s)
	if !r.onDisk() {
		t.Fatal("dropped at start")
	}
	r.cur = plat
	s.CheckPlatform()
	r.acquireWithoutFetch(s)
	if b, _ := os.ReadFile(r.platformFile()); strings.TrimSpace(string(b)) != plat {
		t.Fatalf("stored platform %q", b)
	}
	// Checked, not trusted: a changed file drops it.
	r = newRestarted(t)
	os.Remove(r.platformFile())
	os.WriteFile(filepath.Join(r.root, "eng", "b1", "files", "srv"), []byte("zerver"), 0o755)
	s = r.store(nil)
	r.prepare(s)
	r.cur = plat
	s.CheckPlatform()
	if r.onDisk() || !strings.Contains(r.logs.String(), "engine set dropped") {
		t.Fatal("a set that does not verify is kept")
	}
}

// The set of an engine that ran on through the agent's restart is never
// deleted under it, whatever the check finds, and neither format needs the
// platform to be held.
func TestSetOfARunningEngineNeverDropped(t *testing.T) {
	for _, evict := range []bool{false, true} {
		for _, old := range []bool{false, true} {
			r := newRestarted(t)
			if old {
				os.Remove(r.platformFile())
			}
			s := r.store(func(c *Config) { c.EvictIdle = evict })
			if !s.Hold("eng", "b1") {
				t.Fatal("not held before the platform is known")
			}
			r.prepare(s)
			r.cur = "linux-arm64-vulkan"
			s.CheckPlatform()
			if !r.onDisk() || !s.InUse("eng", "b1") {
				t.Fatalf("evict %v, old %v: the set of a running engine was deleted", evict, old)
			}
			if _, _, err := s.Acquire(context.Background(), "eng", "b1", 0); !errors.Is(err, ErrNotHeld) || !r.onDisk() {
				t.Fatal("not replaced under the engine either:", err)
			}
			s.Release("eng", "b1")
			s.CheckPlatform()
			if r.onDisk() {
				t.Fatal("kept after its engine ended")
			}
		}
	}
}

// A set in RAM whose launch ends while the set is being checked still goes.
func TestIdleSetInRAMGoesAfterTheCheck(t *testing.T) {
	r := newRestarted(t)
	s := r.store(func(c *Config) { c.EvictIdle = true })
	if !s.Hold("eng", "b1") {
		t.Fatal("held")
	}
	r.prepare(s)
	fm := s.fetchLock("eng/b1")
	fm.Lock() // the check runs
	s.Release("eng", "b1")
	fm.Unlock()
	if !r.onDisk() {
		t.Fatal("removed under the check")
	}
	r.cur = plat
	s.CheckPlatform()
	if r.onDisk() || len(s.Sets()) != 0 {
		t.Fatal("an idle set stays in RAM")
	}
}

// A container set has no files and no platform: known from the start.
func TestStoredContainerSetNeedsNoPlatform(t *testing.T) {
	r := newRestarted(t)
	r.st.pkgs["ctr/c1"] = agentproto.EngineManifest{Schema: 1, Engine: "ctr", Build: "c1", Runtime: agentproto.RuntimeContainer,
		Image: &agentproto.EngineImage{Ref: "img@sha256:" + strings.Repeat("a", 64)}}
	first := r.store(nil)
	if _, _, err := first.Acquire(context.Background(), "ctr", "c1", 0); err != nil {
		t.Fatal(err)
	}
	s := r.store(nil)
	r.prepare(s)
	if h := s.sets["ctr/c1"]; h == nil || h.unchecked {
		t.Fatalf("%+v", h)
	}
}

// A program that lost its execute bit cannot be started: the set does not
// verify, and is fetched again.
func TestStoredSetWithAChangedModeFetchedAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no execute bit")
	}
	r := newRestarted(t)
	if err := os.Chmod(filepath.Join(r.root, "eng", "b1", "files", "srv"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := r.store(nil)
	r.prepare(s)
	r.cur = plat
	set, _, err := s.Acquire(context.Background(), "eng", "b1", 0)
	if err != nil || len(r.st.requests) == 0 {
		t.Fatalf("%v, requests %v", err, r.st.requests)
	}
	p, _ := set.Program("srv")
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("%v %v", fi, err)
	}
}

// A set with no stored platform takes its room in the budget before it is
// checked too: a launch of another build evicts it when both do not fit.
func TestOldFormatSetCountsInTheBudget(t *testing.T) {
	for _, dedupe := range []bool{false, true} {
		r := newRestarted(t)
		os.Remove(r.platformFile())
		r.st.add("eng", "b2", map[string]string{"srv": "another server"}, nil) // 14 bytes; b1 has 9
		s := r.store(func(c *Config) { c.BudgetBytes, c.Dedupe = 20, dedupe })
		r.prepare(s)
		if got := s.Sets(); len(got) != 1 || got[0].Bytes != 9 {
			t.Fatalf("%+v", got)
		}
		r.cur = plat
		if _, _, err := s.Acquire(context.Background(), "eng", "b2", 0); err != nil {
			t.Fatal(err)
		}
		if r.onDisk() {
			t.Fatalf("dedupe %v: 23 bytes of sets in a budget of 20", dedupe)
		}
	}
}
