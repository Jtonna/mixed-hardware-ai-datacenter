// Package enginesets holds the engine sets of a node (agent contract 6.17):
// the files of one build of one engine for the node's platform, side by
// side under <programs>/engines/<engine>/<build>/, fetched on demand from
// Potluck's store routes, every file checked against its sha256.
//
// Rules implemented here:
//   - a set is fetched into <build>.part/ and renamed into place only when
//     every file verified; a set that fails is refused whole;
//   - at start every *.part folder is deleted and every held set is checked
//     again (a set that no longer verifies is deleted);
//   - the sets together stay under a byte budget: the least recently used
//     sets go first, never a set in use by a launch;
//   - on a RAM-only node the folder is in RAM and a fetch needs free memory:
//     MemAvailable minus the set and the launch's own need must stay at or
//     above the watchdog floor. Nothing is written anywhere else.
//   - when the folder is in RAM (EvictIdle) a set is removed as soon as no
//     launch uses it, and at start every set no re-adopted launch holds;
//   - with Dedupe, a file whose bytes the agent already holds is a hard link
//     to them, not a second copy (dedupe.go).
package enginesets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/progfile"
)

// ManifestFile is the copy of engine.json kept in each held set.
const ManifestFile = "engine.json"

// filesDir is the sub-folder of a set that holds the platform's files.
const filesDir = "files"

// Config configures a Store.
type Config struct {
	// Root is the engines folder: <programs root>/engines.
	Root string
	// BaseURL is "http://<potluck>"; the store routes are appended.
	BaseURL string
	Client  *http.Client
	// Platform is the node's platform key (from the registration answer).
	Platform func() string
	// BudgetBytes bounds the bytes of all held sets; 0: no bound.
	BudgetBytes int64
	// RAMOnly: the folder is in RAM, so a fetch needs free memory.
	RAMOnly bool
	// EvictIdle: a set is removed as soon as no launch uses it (and at start
	// every set no re-adopted launch holds): the folder is in RAM, where an
	// idle set takes memory a model needs.
	EvictIdle bool
	// MemAvailableMiB reads MemAvailable; FloorMiB is the watchdog floor.
	MemAvailableMiB func() (int64, error)
	FloorMiB        int64
	// DiskFree is the free space of the folder (not RAM-only); nil: no check.
	DiskFree func(path string) (uint64, error)
	// FetchTimeout bounds one whole fetch; default 10 minutes.
	FetchTimeout time.Duration
	Logger       *slog.Logger
	// Now orders the sets by use; default time.Now.
	Now func() time.Time
	// Dedupe: a set file whose sha256, size and mode match a file the agent
	// already holds (Shared, or a file of another held set) is a hard link
	// to that file instead of a fetched copy (dedupe.go).
	Dedupe bool
	// Shared returns files outside the store whose bytes the agent verified,
	// path to sha256 (the release programs); nil: none.
	Shared func() map[string]string
}

// Set is one verified, held engine set.
type Set struct {
	Engine, Build string
	Runtime       string
	// Dir is the folder of the platform's files (runtime program); {engine_dir}.
	Dir string
	// Image is the image by digest (runtime container).
	Image string
	// Files are the set's relative file paths (runtime program).
	Files map[string]bool
	Bytes int64
}

// Program returns the path of a file of the set, or false.
func (s Set) Program(rel string) (string, bool) {
	if s.Files == nil || !s.Files[rel] {
		return "", false
	}
	return filepath.Join(s.Dir, filepath.FromSlash(rel)), true
}

type held struct {
	set   Set
	files []agentproto.EngineFile // as verified, for Dedupe; while unchecked for the budget only
	used  time.Time
	inUse int
	// platform is the one a program set was fetched for; "" when not known
	// (a set stored before PlatformFile existed) and for a container set.
	platform string
	// unchecked: found on disk and not verified yet, because the node's
	// platform is only known once it is registered (CheckPlatform).
	unchecked bool
}

// stale says whether the set must be checked before a launch may use it on
// a node of platform plat.
func (h *held) stale(plat string) bool {
	return h.unchecked || (plat != "" && h.platform != "" && h.platform != plat)
}

// PlatformFile, beside a program set's manifest, names the platform its
// files were fetched for.
const PlatformFile = "platform"

// Store holds the node's engine sets.
type Store struct {
	cfg Config
	log *slog.Logger

	mu       sync.Mutex
	sets     map[string]*held // key engine/build
	fetching map[string]*sync.Mutex

	link   func(oldname, newname string) error // os.Link; tests replace it
	unlink func(name string) error             // os.Remove; tests replace it
}

// ErrNotHeld wraps every failure to get a set (engine_not_held).
var ErrNotHeld = errors.New("engine set not held")

// ErrNoPlatform: the set has no files for the node's platform
// (runtime_unsupported).
var ErrNoPlatform = errors.New("no files for this platform")

// New returns a Store. Call Prepare once before use.
func New(cfg Config) *Store {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Minute}
	}
	if cfg.FetchTimeout == 0 {
		cfg.FetchTimeout = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	l := cfg.Logger
	if l == nil {
		l = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Store{cfg: cfg, log: l, sets: map[string]*held{}, fetching: map[string]*sync.Mutex{}, link: os.Link, unlink: os.Remove}
}

func key(engine, build string) string { return engine + "/" + build }

func (s *Store) setDir(engine, build string) string {
	return filepath.Join(s.cfg.Root, engine, build)
}

func (s *Store) platform() string {
	if s.cfg.Platform == nil {
		return ""
	}
	return s.cfg.Platform()
}

// Prepare deletes every *.part folder and takes up the sets on disk. They
// are checked again here when the node's platform is known; an agent that
// starts does not know it, and CheckPlatform checks them after registration.
func (s *Store) Prepare() error {
	if err := os.MkdirAll(s.cfg.Root, 0o755); err != nil {
		return err
	}
	engines, err := os.ReadDir(s.cfg.Root)
	if err != nil {
		return err
	}
	found := map[string]*held{}
	for _, e := range engines {
		edir := filepath.Join(s.cfg.Root, e.Name())
		if !e.IsDir() || !agentproto.ValidEngineName(e.Name()) {
			os.RemoveAll(edir)
			continue
		}
		builds, _ := os.ReadDir(edir)
		for _, b := range builds {
			bdir := filepath.Join(edir, b.Name())
			if !b.IsDir() || !agentproto.ValidEngineName(b.Name()) {
				os.RemoveAll(bdir) // *.part and anything else
				continue
			}
			h, err := s.load(e.Name(), b.Name())
			if err != nil {
				s.log.Warn("engine set dropped at start", "engine", e.Name(), "build", b.Name(), "err", err)
				os.RemoveAll(bdir)
				continue
			}
			found[key(e.Name(), b.Name())] = h
		}
	}
	s.mu.Lock()
	// A launch re-adopted before Prepare already holds its set (Hold).
	for k, h := range s.sets {
		if f := found[k]; f != nil && h.inUse > 0 {
			f.inUse = h.inUse
		}
	}
	var idle []Set
	if s.cfg.EvictIdle {
		for k, h := range found {
			if h.inUse == 0 {
				idle = append(idle, h.set)
				delete(found, k)
			}
		}
	}
	s.sets = found
	s.mu.Unlock()
	for _, set := range idle {
		s.remove(set)
	}
	s.CheckPlatform()
	return nil
}

// CheckPlatform checks the held sets that were not verified for the node's
// platform yet, and deletes those that are for another platform or do not
// verify. A set in use is never deleted. It does nothing while the platform
// is not known. Call it once the node is registered; a launch that comes
// first checks its own set (Acquire).
func (s *Store) CheckPlatform() {
	plat := s.platform()
	if plat == "" {
		return
	}
	s.mu.Lock()
	var keys []string
	for k, h := range s.sets {
		if h.stale(plat) {
			keys = append(keys, k)
		}
	}
	s.mu.Unlock()
	sort.Strings(keys)
	for _, k := range keys {
		s.checkIdle(k, plat)
	}
}

// checkIdle is check for a set no launch is taking up right now.
func (s *Store) checkIdle(k, plat string) {
	fm := s.fetchLock(k)
	if !fm.TryLock() {
		return // a launch is taking this set up, and checks it itself
	}
	defer fm.Unlock()
	s.check(k, plat)
	// A launch that ended during the check could not evict its set.
	s.mu.Lock()
	h := s.sets[k]
	if h == nil || !s.cfg.EvictIdle || h.inUse > 0 {
		s.mu.Unlock()
		return
	}
	delete(s.sets, k)
	s.mu.Unlock()
	s.remove(h.set)
}

// check verifies set k for platform plat when it is stale. A set that fails
// is deleted, or stays stale while a launch uses it. The caller holds the
// set's fetch lock.
func (s *Store) check(k, plat string) {
	s.mu.Lock()
	h := s.sets[k]
	if h == nil || plat == "" || !h.stale(plat) {
		s.mu.Unlock()
		return
	}
	engine, build, was := h.set.Engine, h.set.Build, h.platform
	s.mu.Unlock()
	var set Set
	var files []agentproto.EngineFile
	var err error
	if was != "" && was != plat {
		err = fmt.Errorf("%w %q: it was fetched for %q", ErrNoPlatform, plat, was)
	} else {
		set, files, err = s.verifyHeld(engine, build, plat)
	}
	if err == nil && was == "" {
		if werr := s.writePlatform(s.setDir(engine, build), plat); werr != nil {
			s.log.Debug("engine set platform not stored", "engine", engine, "build", build, "err", werr)
		}
	}
	s.mu.Lock()
	if s.sets[k] != h { // evicted meanwhile
		s.mu.Unlock()
		return
	}
	if err == nil {
		h.set, h.files, h.platform, h.unchecked = set, files, plat, false
		s.mu.Unlock()
		return
	}
	if h.inUse > 0 {
		s.mu.Unlock()
		s.log.Warn("engine set does not verify; kept while a launch uses it", "engine", engine, "build", build, "err", err)
		return
	}
	delete(s.sets, k)
	s.mu.Unlock()
	s.log.Warn("engine set dropped", "engine", engine, "build", build, "err", err)
	os.RemoveAll(s.setDir(engine, build))
}

func (s *Store) writePlatform(dir, plat string) error {
	return os.WriteFile(filepath.Join(dir, PlatformFile), []byte(plat+"\n"), 0o644)
}

// fetchLock is the lock a fetch or a check of set k holds.
func (s *Store) fetchLock(k string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	fm := s.fetching[k]
	if fm == nil {
		fm = &sync.Mutex{}
		s.fetching[k] = fm
	}
	return fm
}

// readManifest reads a held set's manifest copy.
func (s *Store) readManifest(engine, build string) (m agentproto.EngineManifest, err error) {
	b, err := os.ReadFile(filepath.Join(s.setDir(engine, build), ManifestFile))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	if m.Engine != engine || m.Build != build {
		return m, fmt.Errorf("manifest names %s/%s", m.Engine, m.Build)
	}
	return m, nil
}

// load takes up a set found on disk. It hashes nothing: a program set is
// unchecked until its files were verified for the node's platform.
func (s *Store) load(engine, build string) (*held, error) {
	m, err := s.readManifest(engine, build)
	if err != nil {
		return nil, err
	}
	dir := s.setDir(engine, build)
	h := &held{}
	if fi, err := os.Stat(filepath.Join(dir, ManifestFile)); err == nil {
		h.used = fi.ModTime()
	}
	if m.Runtime != agentproto.RuntimeProgram {
		h.set, h.files, err = s.planSet(m, "")
		return h, err
	}
	h.unchecked = true
	h.set = Set{Engine: engine, Build: build, Runtime: m.Runtime}
	if b, err := os.ReadFile(filepath.Join(dir, PlatformFile)); err == nil {
		plat := strings.TrimSpace(string(b))
		if set, files, err := s.planSet(m, plat); err == nil {
			h.set, h.files, h.platform = set, files, plat
		}
	}
	if h.platform == "" {
		h.set.Dir = filepath.Join(dir, filesDir)
		h.files = filesOnDisk(h.set.Dir)
		for _, f := range h.files {
			h.set.Bytes += f.Size
		}
	}
	return h, nil
}

// filesOnDisk lists the files under dir with their sizes, for the budget: a
// set of an unknown platform takes its room before it is checked.
func filesOnDisk(dir string) (files []agentproto.EngineFile) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if rel, err := filepath.Rel(dir, p); err == nil {
			files = append(files, agentproto.EngineFile{Path: filepath.ToSlash(rel), Size: fi.Size()})
		}
		return nil
	})
	return files
}

// verifyHeld re-hashes a held set's files for platform plat from its
// manifest copy.
func (s *Store) verifyHeld(engine, build, plat string) (Set, []agentproto.EngineFile, error) {
	m, err := s.readManifest(engine, build)
	if err != nil {
		return Set{}, nil, err
	}
	set, files, err := s.planSet(m, plat)
	if err != nil {
		return Set{}, nil, err
	}
	for _, f := range files {
		p := filepath.Join(set.Dir, filepath.FromSlash(f.Path))
		sum, n, err := hashFile(p)
		if err != nil {
			return Set{}, nil, err
		}
		if !strings.EqualFold(sum, f.SHA256) || (f.Size > 0 && n != f.Size) {
			return Set{}, nil, fmt.Errorf("%s does not verify", f.Path)
		}
		if err := checkMode(p, f); err != nil {
			return Set{}, nil, err
		}
	}
	return set, files, nil
}

// planSet checks a manifest for platform plat and returns the set it makes
// and the files to hold.
func (s *Store) planSet(m agentproto.EngineManifest, plat string) (Set, []agentproto.EngineFile, error) {
	if !agentproto.ValidEngineName(m.Engine) || !agentproto.ValidEngineName(m.Build) {
		return Set{}, nil, fmt.Errorf("engine %q build %q: not valid names", m.Engine, m.Build)
	}
	set := Set{Engine: m.Engine, Build: m.Build, Runtime: m.Runtime}
	switch m.Runtime {
	case agentproto.RuntimeProgram:
		fs, ok := m.Platforms[plat]
		if plat == "" || !ok || len(fs.Files) == 0 {
			return Set{}, nil, fmt.Errorf("%w %q", ErrNoPlatform, plat)
		}
		set.Dir = filepath.Join(s.setDir(m.Engine, m.Build), filesDir)
		set.Files = map[string]bool{}
		for _, f := range fs.Files {
			if err := agentproto.CheckRelPath(f.Path); err != nil {
				return Set{}, nil, err
			}
			if !isHex64(f.SHA256) {
				return Set{}, nil, fmt.Errorf("%s: sha256 %q is not 64 hex digits", f.Path, f.SHA256)
			}
			if f.Size < 0 {
				return Set{}, nil, fmt.Errorf("%s: negative size", f.Path)
			}
			if set.Files[f.Path] {
				return Set{}, nil, fmt.Errorf("%s is listed twice", f.Path)
			}
			set.Files[f.Path] = true
			set.Bytes += f.Size
		}
		return set, fs.Files, nil
	case agentproto.RuntimeContainer:
		if m.Image == nil || !agentproto.ImageDigestRE.MatchString(m.Image.Ref) {
			return Set{}, nil, errors.New("a container package needs an image by digest (<repo>@sha256:<64 hex>); tags are refused")
		}
		set.Image = m.Image.Ref
		return set, nil, nil
	}
	return Set{}, nil, fmt.Errorf("runtime %q is not program or container", m.Runtime)
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Acquire returns the set, fetching it first when it is not held, and marks
// it in use until Release. reserveMiB is the memory the launch itself will
// need (RAM-only nodes: the fetch must leave room for it). fetched says that
// the set was not held, so a fetch was tried, also when it failed. Errors
// wrap ErrNotHeld or ErrNoPlatform.
func (s *Store) Acquire(ctx context.Context, engine, build string, reserveMiB int64) (_ Set, fetched bool, _ error) {
	if !agentproto.ValidEngineName(engine) || !agentproto.ValidEngineName(build) {
		return Set{}, false, fmt.Errorf("%w: engine %q build %q are not valid names", ErrNotHeld, engine, build)
	}
	k := key(engine, build)
	fm := s.fetchLock(k)
	fm.Lock() // one fetch of a set at a time
	defer fm.Unlock()
	plat := s.platform()
	s.check(k, plat)
	s.mu.Lock()
	h := s.sets[k]
	if h != nil && h.stale(plat) && h.inUse > 0 {
		s.mu.Unlock()
		return Set{}, false, s.notHeld("%s/%s does not verify for this node, and a launch still uses it", engine, build)
	}
	if h != nil && !h.stale(plat) {
		h.inUse++
		h.used = s.cfg.Now()
		set := h.set
		s.mu.Unlock()
		s.touch(set)
		return set, false, nil
	}
	s.mu.Unlock()
	set, files, err := s.fetch(ctx, engine, build, plat, reserveMiB)
	if err != nil {
		return Set{}, true, err
	}
	h = &held{set: set, files: files, used: s.cfg.Now(), inUse: 1}
	if set.Runtime == agentproto.RuntimeProgram {
		h.platform = plat
	}
	s.mu.Lock()
	s.sets[k] = h
	s.mu.Unlock()
	return set, true, nil
}

// Hold marks a held set in use without fetching (a launch re-adopted after
// an agent restart). It reports false when the set is not held.
func (s *Store) Hold(engine, build string) bool {
	k := key(engine, build)
	s.mu.Lock()
	if h := s.sets[k]; h != nil {
		h.inUse++
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	// Re-adoption runs before Prepare has read the folder: a set on disk is
	// held from here, so neither the budget, nor idle eviction, nor the check
	// once the platform is known can take it from the launch. It is not
	// hashed here: the launch's lease runs down until it is re-adopted.
	if !agentproto.ValidEngineName(engine) || !agentproto.ValidEngineName(build) {
		return false
	}
	h, err := s.load(engine, build)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.sets[k]; h != nil {
		h.inUse++
		return true
	}
	h.used, h.inUse = s.cfg.Now(), 1
	s.sets[k] = h
	return true
}

// Release ends one use of a set. With EvictIdle the set is removed when
// that was its last use, unless a fetch or use of the same set is starting
// right now (its fetch lock is taken), which then keeps it.
func (s *Store) Release(engine, build string) {
	k := key(engine, build)
	s.mu.Lock()
	h := s.sets[k]
	if h == nil || h.inUse == 0 {
		s.mu.Unlock()
		return
	}
	h.inUse--
	h.used = s.cfg.Now()
	if !s.cfg.EvictIdle || h.inUse > 0 {
		s.mu.Unlock()
		return
	}
	fm := s.fetching[k]
	if fm == nil {
		fm = &sync.Mutex{}
		s.fetching[k] = fm
	}
	s.mu.Unlock()
	if !fm.TryLock() {
		return
	}
	defer fm.Unlock()
	s.mu.Lock()
	if s.sets[k] != h || h.inUse > 0 {
		s.mu.Unlock()
		return
	}
	delete(s.sets, k)
	s.mu.Unlock()
	s.remove(h.set)
}

func (s *Store) touch(set Set) {
	now := s.cfg.Now()
	os.Chtimes(filepath.Join(s.setDir(set.Engine, set.Build), ManifestFile), now, now)
}

// Sets lists the held sets for the heartbeat, sorted. A set not checked yet
// is listed too: Potluck does not remove a build that a node holds, and one
// removed and imported again under the same name would leave this node with
// the old files.
func (s *Store) Sets() []agentproto.EngineSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agentproto.EngineSet, 0, len(s.sets))
	for _, h := range s.sets {
		out = append(out, agentproto.EngineSet{Engine: h.set.Engine, Build: h.set.Build, Bytes: h.set.Bytes})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Engine != out[j].Engine {
			return out[i].Engine < out[j].Engine
		}
		return out[i].Build < out[j].Build
	})
	return out
}

// InUse reports whether a set is in use (tests and status).
func (s *Store) InUse(engine, build string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.sets[key(engine, build)]
	return h != nil && h.inUse > 0
}

func (s *Store) notHeld(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrNotHeld, fmt.Sprintf(format, a...))
}

func (s *Store) get(ctx context.Context, p string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.cfg.BaseURL, "/")+p, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d: %s", p, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

func (s *Store) fetch(ctx context.Context, engine, build, plat string, reserveMiB int64) (Set, []agentproto.EngineFile, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.FetchTimeout)
	defer cancel()
	began := time.Now()
	resp, err := s.get(ctx, agentproto.EngineManifestPath(url.PathEscape(engine), url.PathEscape(build)))
	if err != nil {
		return Set{}, nil, s.notHeld("manifest: %v", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil {
		return Set{}, nil, s.notHeld("manifest: %v", err)
	}
	var m agentproto.EngineManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Set{}, nil, s.notHeld("manifest: %v", err)
	}
	if m.Engine != engine || m.Build != build {
		return Set{}, nil, s.notHeld("the manifest names %s/%s, not %s/%s", m.Engine, m.Build, engine, build)
	}
	set, files, err := s.planSet(m, plat)
	if errors.Is(err, ErrNoPlatform) {
		return Set{}, nil, fmt.Errorf("%w: %s/%s has %v", ErrNoPlatform, engine, build, err)
	}
	if err != nil {
		return Set{}, nil, s.notHeld("%v", err)
	}
	final := s.setDir(engine, build)
	part := final + ".part"
	os.RemoveAll(part)
	if err := os.MkdirAll(filepath.Join(part, filesDir), 0o755); err != nil {
		return Set{}, nil, s.notHeld("%v", err)
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(part)
		}
	}()
	// Files already held are linked first: they need no room and no fetch.
	linked, toFetch := s.linkHeld(part, files)
	var fetchBytes int64
	for _, f := range toFetch {
		fetchBytes += f.Size
	}
	if err := s.makeRoom(fetchBytes, linked, reserveMiB); err != nil {
		return Set{}, nil, s.notHeld("%v", err)
	}
	for _, f := range toFetch {
		if err := s.fetchFile(ctx, engine, build, plat, part, f); err != nil {
			return Set{}, nil, s.notHeld("%s: %v", f.Path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(part, ManifestFile), raw, 0o644); err != nil {
		return Set{}, nil, s.notHeld("%v", err)
	}
	if set.Runtime == agentproto.RuntimeProgram {
		if err := s.writePlatform(part, plat); err != nil {
			return Set{}, nil, s.notHeld("%v", err)
		}
	}
	os.RemoveAll(final)
	if err := os.Rename(part, final); err != nil {
		return Set{}, nil, s.notHeld("%v", err)
	}
	ok = true
	s.log.Info("engine set fetched and verified", "engine", engine, "build", build, "runtime", set.Runtime,
		"files", len(files), "linked", len(linked), "bytes", set.Bytes, "seconds", time.Since(began).Round(100*time.Millisecond).Seconds())
	return set, files, nil
}

func (s *Store) fetchFile(ctx context.Context, engine, build, plat, part string, f agentproto.EngineFile) error {
	segs := strings.Split(f.Path, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	resp, err := s.get(ctx, agentproto.EngineFilePath(url.PathEscape(engine), url.PathEscape(build), url.PathEscape(plat), path.Join(segs...)))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dst := filepath.Join(part, filesDir, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// O_EXCL: a fetch only ever creates a new file in the fresh .part folder,
	// so it can never write into a file that exists (a hard link, Dedupe).
	// progfile: the file is started later, so no forked child may inherit it
	// open for writing.
	out, err := progfile.Create(dst, os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	var r io.Reader = resp.Body
	if f.Size > 0 {
		r = io.LimitReader(resp.Body, f.Size+1) // a longer answer fails the size check, not the disk
	}
	n, err := io.Copy(io.MultiWriter(out, h), r)
	if err = out.Finish(err); err != nil {
		return err
	}
	if f.Size > 0 && n != f.Size {
		return fmt.Errorf("size %d, want %d", n, f.Size)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(sum, f.SHA256) {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", sum, f.SHA256)
	}
	mode, err := fileMode(f)
	if err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// checkMode checks that p still has the mode fetchFile gave it: a program
// that lost its execute bit cannot be started. Windows keeps no such mode.
func checkMode(p string, f agentproto.EngineFile) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	want, err := fileMode(f)
	if err != nil {
		return err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != want {
		return fmt.Errorf("%s has mode %v, want %v", f.Path, fi.Mode(), want)
	}
	return nil
}

// fileMode is the mode a set file gets from its manifest entry.
func fileMode(f agentproto.EngineFile) (os.FileMode, error) {
	if f.Mode == "" {
		return 0o644, nil
	}
	v, err := strconv.ParseUint(f.Mode, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("mode %q: %v", f.Mode, err)
	}
	return os.FileMode(v) & 0o755, nil // never setuid, never world-writable
}

// makeRoom evicts the least recently used sets not in use until bytes (the
// files still to fetch) fit the budget beside what the held sets and the
// files already linked into the new set take (heldBytesLocked), then checks
// free space (disk) or free memory (RAM-only) for bytes.
func (s *Store) makeRoom(bytes int64, linked []string, reserveMiB int64) error {
	if b := s.cfg.BudgetBytes; b > 0 {
		if bytes > b {
			return fmt.Errorf("the set is %d MiB, more than the engine set budget of %d MiB", bytes>>20, b>>20)
		}
		for {
			s.mu.Lock()
			total := s.heldBytesLocked(linked)
			if total+bytes <= b {
				s.mu.Unlock()
				break
			}
			victim, inUse := s.victimLocked(linked, bytes, b, total)
			if victim == nil {
				s.mu.Unlock()
				return fmt.Errorf("the set (%d MiB) does not fit the engine set budget of %d MiB: %d MiB are held by sets in use", bytes>>20, b>>20, inUse>>20)
			}
			delete(s.sets, key(victim.set.Engine, victim.set.Build))
			s.mu.Unlock()
			s.remove(victim.set)
		}
	}
	if s.cfg.RAMOnly {
		if s.cfg.MemAvailableMiB == nil {
			return errors.New("RAM-only node: no MemAvailable figure, so no set is fetched")
		}
		avail, err := s.cfg.MemAvailableMiB()
		if err != nil {
			return fmt.Errorf("RAM-only node: MemAvailable: %v", err)
		}
		need := (bytes+(1<<20)-1)>>20 + reserveMiB
		if avail-need < s.cfg.FloorMiB {
			return fmt.Errorf("RAM-only node: MemAvailable %d MiB minus the set (%d MiB) and the launch (%d MiB) leaves less than the watchdog floor of %d MiB",
				avail, (bytes+(1<<20)-1)>>20, reserveMiB, s.cfg.FloorMiB)
		}
		return nil
	}
	if s.cfg.DiskFree != nil {
		free, err := s.cfg.DiskFree(s.cfg.Root)
		if err != nil {
			return fmt.Errorf("free space of %s: %v", s.cfg.Root, err)
		}
		if free < uint64(bytes) {
			return fmt.Errorf("not enough free space in %s: need %d MiB, have %d MiB", s.cfg.Root, bytes>>20, free>>20)
		}
	}
	return nil
}

func (s *Store) remove(set Set) {
	if err := os.RemoveAll(s.setDir(set.Engine, set.Build)); err != nil {
		s.log.Warn("engine set eviction", "engine", set.Engine, "build", set.Build, "err", err)
		return
	}
	s.log.Info("engine set evicted", "engine", set.Engine, "build", set.Build, "bytes", set.Bytes)
	edir := filepath.Join(s.cfg.Root, set.Engine)
	if ents, err := os.ReadDir(edir); err == nil && len(ents) == 0 {
		os.Remove(edir)
	}
}

// Budget returns the byte budget and whether idle sets are removed.
func (s *Store) Budget() (bytes int64, evictIdle bool) {
	return s.cfg.BudgetBytes, s.cfg.EvictIdle
}
