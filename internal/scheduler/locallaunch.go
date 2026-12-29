package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/placeholder"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Script roles on the scheduler's own machine (R4, docs/script-profiles.md
// "Roles on the scheduler's machine").
//
// The serving role of a script plan may run on the scheduler's machine, as
// a kind llama load's llama-server does with host: server. It runs here, in
// the scheduler's process tree, exactly as such a child does:
//
//   - the same instance.ProcessLauncher (Options.Launcher): ports from the
//     same allocator and range, the same process group, graceful stop and
//     KillAll on the fatal path, its output in child_log_dir and the
//     central log store (the launcher's Tap), nothing adopted across a
//     restart (the children die with the scheduler's container);
//   - bound to 127.0.0.1 when its script passes {bind}, as the local
//     llama-server is (core fills {bind} but does not force it: a role
//     that binds 0.0.0.0 is reachable from the compose network and the
//     host); no container is started and no port is published, so the
//     machine's firewall is never involved;
//   - the program is a verified file of the scheduler's own engine store,
//     for the scheduler's own platform key (LocalPlatform), never fetched;
//   - its placeholders are expanded by the agent's own package
//     (internal/agent/placeholder); {key} is refused in args (the process
//     list), {keyfile} is a 0600 file under KeyDir removed once the process
//     ends; the health polls and the proxy send the launch key.
//
// Launches here are OFF by default. They run only engine builds whose
// files the operator pinned in a static allowlist (EnvLocalEngines), read
// once at start from the scheduler's environment, never from the API, the
// config document or a config import, and never changed at run time. An
// entry pins a build by name AND by the digest of the whole build, every
// platform, tools and lib (enginestore.BuildDigest): a build name alone
// pins nothing, since a build that is neither active nor in use can be
// removed and imported again with other bytes under the same name, and a
// merge adds a platform to a build in use (keyless API writes); a digest of
// one platform alone would not see the merge. Every plan check and every start compares the
// build in the store now with the entry, and ProgramPath checks the
// program file against the manifest's sha256 as it is opened.

// The local launch settings (environment of the scheduler's machine).
const (
	// EnvLocalPlatform is the scheduler's own platform key; default
	// DefaultLocalPlatform().
	EnvLocalPlatform = "LLM_SCHEDULER_LOCAL_PLATFORM"
	// EnvLocalUID and EnvLocalGID are the user and group the roles run as
	// when the scheduler runs as root (default DefaultLocalUID): never the
	// probe sandbox's, which must be free of processes before each probe.
	EnvLocalUID = "LLM_SCHEDULER_LOCAL_UID"
	EnvLocalGID = "LLM_SCHEDULER_LOCAL_GID"
	// EnvLocalEngines is the allowlist: entries
	// "engine/build@sha256:<64 hex>", separated by commas or white space.
	// Empty or unset: no launch here (the default).
	EnvLocalEngines = "LLM_SCHEDULER_LOCAL_ENGINES"
)

// DefaultLocalUID is the roles' user and group when the scheduler runs as
// root: dedicated, apart from the probe sandbox's (DefaultProbeUID).
const DefaultLocalUID = 64998

// LocalDocs is where the operator reads how to allow launches here.
const LocalDocs = `docs/script-profiles.md, "Roles on the scheduler's machine"`

// DefaultLocalPlatform is the scheduler machine's platform key:
// "scheduler-" and its tools platform (for example
// scheduler-linux-x86_64). No node has such a key, so a package's files
// for it are only ever run here.
func DefaultLocalPlatform() string { return "scheduler-" + DefaultToolsPlatform() }

// localGeteuid is os.Geteuid (a test sets another).
var localGeteuid = os.Geteuid

// LocalLaunch starts a script plan's serving role on the scheduler's
// machine (Options.Local).
type LocalLaunch struct {
	// Launcher is the scheduler's child launcher (Options.Launcher).
	Launcher instance.Launcher
	// Engines is the scheduler's engine store; Platform its own key.
	Engines  enginestore.Store
	Platform string
	// Allowed are the engine builds roles may run from here, each with the
	// digest of the whole build (enginestore.BuildDigest, "sha256:<hex>").
	// Set once, at start (ParseLocalEngines).
	Allowed map[enginestore.Ref]string
	// Pinned is the allowlist as parsed at start, before an entry is
	// dropped or launches are turned off: AllowlistEntry protects these
	// builds from removal whatever stops launches (nil: Allowed).
	Pinned map[enginestore.Ref]string
	// ModelsDir is the scheduler's models folder ({models}); FilePath
	// resolves {file:<rel>} inside it (ScriptDeps.FilePath).
	ModelsDir string
	FilePath  func(rel string) (string, bool)
	// KeyDir holds the key files ({keyfile}), mode 0700 (0711 with RunAs,
	// so the roles' user can reach its own file); emptied by Prepare.
	KeyDir string
	// Off, when set, is why no launch may run here whatever Allowed says
	// (for example a key folder that could not be made).
	Off string
	// RunAs, when set, is the user and group the roles run as (not the
	// scheduler's own; kind llama children are not affected): their key
	// files are given to it, KeyDir is only traversable (0711).
	RunAs *instance.Credential
	// rootAsRoot lets a root scheduler without RunAs start roles as root,
	// as this package's tests do (run as root in a container, with test
	// folders the roles' user could not reach). Nothing outside the
	// package can set it: there StartGeneric refuses that combination.
	rootAsRoot bool
	// Helper is the probe helper's command line roles start through on
	// Linux (nil: /proc/self/exe ProbeHelperArg, the scheduler binary;
	// localharden_linux.go). Tests set it.
	Helper []string

	dropped []LocalStatusEntry // KeepMatching's, for the status
	closed  bool               // Shutdown has run: no role starts (guarded by localLive.mu)
	// prepared: Prepare passed its PID namespace check with RunAs, so the
	// roles' uid may be reaped (at start, after the last role, at exit).
	// Without it nothing is ever killed by uid.
	prepared bool
}

// ErrNoOwnPIDNamespace: the scheduler runs in the host's PID namespace,
// where the roles' uid may be someone else's; local launches are off and
// nothing is killed by uid.
var ErrNoOwnPIDNamespace = errors.New("the scheduler does not run in a PID namespace of its own (a container), so the roles' user could be another program's: local launches need one")

// Shutdown ends local launches at the scheduler's exit, on every exit
// path (a clean stop, a signal, the fatal path): no role starts afterwards,
// and, when local launches were on here (Prepare passed: an allowlist and
// a PID namespace of the scheduler's own), every process of the roles'
// user is killed and waited for, as the reap does; otherwise nothing is
// killed. That is each role's process group and whatever left it (a
// descendant in a new session, a double fork): kill(-1) as that uid
// reaches all its processes in one pass, and a role cannot fork past it.
// A role whose helper has not dropped to the uid yet is not reached; its
// child is killed with the launcher's others, and its parent-death signal
// fires when the scheduler ends. What a crash leaves: the threat model in
// docs/script-profiles.md. Safe on nil and twice.
func (l *LocalLaunch) Shutdown() error {
	if l == nil {
		return nil
	}
	localLive.mu.Lock()
	defer supervise.Unlocked("locallaunch", localLive.mu.Unlock)
	l.closed = true
	return l.reapRoles()
}

// localLive counts the running roles of each roles' uid, so the uid is
// reaped when its last role has ended and before its first starts
// (reapRoles). Per uid, not per launcher: the reap reaches every process
// of the uid.
var localLive struct {
	mu sync.Mutex
	n  map[uint32]int
}

// isClosed: Shutdown has run (l.closed, under localLive.mu).
func (l *LocalLaunch) isClosed() bool {
	localLive.mu.Lock()
	defer supervise.Unlocked("locallaunch", localLive.mu.Unlock)
	return l.closed
}

// roleStarting counts a role of RunAs in before it starts; the first one
// reaps the uid first (what an earlier run left). The returned function
// counts it out again: after its exit, or at once when its start failed.
func (l *LocalLaunch) roleStarting() (func(), error) {
	if l.RunAs == nil {
		if l.isClosed() {
			return nil, fmt.Errorf("%s: the scheduler is stopping", ReasonNotCapable)
		}
		return func() {}, nil
	}
	uid := l.RunAs.UID
	if err := l.countIn(uid); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if l.countOut(uid) {
				// the exit is reported meanwhile; a new start waits for the reap
				go supervise.Once("locallaunch.reap", func() { l.reapIfNone(uid) }, nil)
			}
		})
	}, nil
}

// countIn counts a role of uid in, reaping uid first when none runs.
func (l *LocalLaunch) countIn(uid uint32) error {
	localLive.mu.Lock()
	defer supervise.Unlocked("locallaunch", localLive.mu.Unlock)
	if l.closed {
		return fmt.Errorf("%s: the scheduler is stopping", ReasonNotCapable)
	}
	if localLive.n == nil {
		localLive.n = map[uint32]int{}
	}
	if localLive.n[uid] == 0 {
		if err := l.reapRoles(); err != nil {
			return fmt.Errorf("the roles' user cannot be cleared before a start: %v", err)
		}
	}
	localLive.n[uid]++
	return nil
}

// countOut counts a role of uid out and says whether it was the last.
func (l *LocalLaunch) countOut(uid uint32) bool {
	localLive.mu.Lock()
	defer supervise.Unlocked("locallaunch", localLive.mu.Unlock)
	localLive.n[uid]--
	return localLive.n[uid] == 0
}

// reapIfNone reaps uid when still no role of it runs. An error is found
// again by the next start, which then refuses.
func (l *LocalLaunch) reapIfNone(uid uint32) {
	localLive.mu.Lock()
	defer supervise.Unlocked("locallaunch", localLive.mu.Unlock)
	if localLive.n[uid] == 0 {
		l.reapRoles()
	}
}

var localDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ParseLocalEngines reads an allowlist (EnvLocalEngines): entries
// "engine/build@sha256:<64 lower-case hex>" separated by commas or white
// space. Names are full engine and build names (enginestore.ValidName):
// no wildcard of any kind. A malformed entry, or one build named twice
// with two digests, is an error; the caller then allows nothing to run.
// The map holds every entry that parses even then (the first digest of a
// build named with two), so the pins still keep their builds from removal.
func ParseLocalEngines(text string) (map[enginestore.Ref]string, error) {
	out := map[enginestore.Ref]string{}
	var bad error
	for _, f := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n' }) {
		name, digest, ok := strings.Cut(f, "@")
		eng, build, ok2 := strings.Cut(name, "/")
		if !ok || !ok2 || !enginestore.ValidName(eng) || !enginestore.ValidName(build) || !localDigestRE.MatchString(digest) {
			bad = cmp.Or(bad, fmt.Errorf("%q is not engine/build@sha256:<64 hex> (full names, no wildcards)", f))
			continue
		}
		r := enginestore.Ref{Engine: eng, Build: build}
		if d, dup := out[r]; dup && d != digest {
			bad = cmp.Or(bad, fmt.Errorf("%s/%s is listed with two digests", eng, build))
			continue
		}
		out[r] = digest
	}
	return out, bad
}

// LocalEntry is the allowlist entry that pins ref as the store holds it
// now (its whole build), when it has files for platform ("engine/build@sha256:<hex>"); ok is false when the
// store has no files of ref for platform.
func LocalEntry(st enginestore.Store, ref enginestore.Ref, platform string) (string, bool) {
	if st == nil {
		return "", false
	}
	p, ok := st.Get(ref)
	if !ok {
		return "", false
	}
	if _, ok := p.Platforms[platform]; !ok {
		return "", false
	}
	return ref.Engine + "/" + ref.Build + "@sha256:" + enginestore.BuildDigest(p), true
}

// KeepMatching drops from Allowed, once at start, every entry the store
// cannot run now: its build missing, without files for Platform, or with
// files other than the ones the entry pins. It returns them with why
// ("entry: reason"), for a warning. The checks at every plan and start
// stay: a build removed and imported again later is refused then too.
func (l *LocalLaunch) KeepMatching() []string {
	var dropped []string
	for r, d := range l.Allowed {
		if why := l.allows(r); why != "" {
			dropped = append(dropped, r.Engine+"/"+r.Build+"@"+d+": "+why)
		}
	}
	for _, e := range dropped {
		entry, why, _ := strings.Cut(e, ": ")
		l.dropped = append(l.dropped, LocalStatusEntry{Entry: entry, Refused: "dropped at start: " + why})
		name, _, _ := strings.Cut(e, "@")
		eng, build, _ := strings.Cut(name, "/")
		delete(l.Allowed, enginestore.Ref{Engine: eng, Build: build})
	}
	sort.Strings(dropped)
	sort.Slice(l.dropped, func(i, j int) bool { return l.dropped[i].Entry < l.dropped[j].Entry })
	return dropped
}

// Prepare makes KeyDir and removes what a previous run left in it.
func (l *LocalLaunch) Prepare() error {
	if l.KeyDir == "" {
		return errors.New("no key folder")
	}
	if l.RunAs != nil {
		// the reaps kill every process of the roles' uid: only where that
		// uid can be no one else's, a PID namespace of the scheduler's own
		if own, err := ownPIDNamespace(); !own {
			return fmt.Errorf("%w (%v)", ErrNoOwnPIDNamespace, err)
		}
		l.prepared = true
	}
	if err := os.MkdirAll(l.KeyDir, 0o700); err != nil {
		return err
	}
	ents, err := os.ReadDir(l.KeyDir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		os.Remove(filepath.Join(l.KeyDir, e.Name()))
	}
	if err := l.reapRoles(); err != nil { // what a scheduler that died left of its roles
		return err
	}
	mode := os.FileMode(0o700)
	if l.RunAs != nil {
		mode = 0o711 // the roles' user opens its own key file, lists nothing
	}
	return os.Chmod(l.KeyDir, mode)
}

// offWords says why no launch may run here at all ("" when some may).
func (l *LocalLaunch) offWords() string {
	switch {
	case l != nil && l.Off != "": // first: a malformed list must not read as an empty one
		return "local launches are off: " + l.Off
	case l == nil || len(l.Allowed) == 0:
		return fmt.Sprintf("local launches are off: no engine build is allowed on the scheduler's machine; see %s (%s)", LocalDocs, EnvLocalEngines)
	}
	return ""
}

// allows says why ref may not run here ("" when it may): it must be in
// the allowlist, have files for Platform, and the whole build in the store
// must be the one its entry pins (BuildDigest).
func (l *LocalLaunch) allows(ref enginestore.Ref) string {
	if why := l.offWords(); why != "" {
		return why
	}
	want, ok := l.Allowed[ref]
	if !ok {
		return fmt.Sprintf("engine build %s/%s is not in the scheduler machine's allowlist (%s)", ref.Engine, ref.Build, EnvLocalEngines)
	}
	var pkg enginestore.Package
	if l.Engines != nil {
		pkg, ok = l.Engines.Get(ref)
	}
	if _, has := pkg.Platforms[l.Platform]; !ok || !has {
		return fmt.Sprintf("engine build %s/%s is allowed on the scheduler's machine, but the store has no files of it for %s", ref.Engine, ref.Build, l.Platform)
	}
	if got := "sha256:" + enginestore.BuildDigest(pkg); got != want {
		return fmt.Sprintf("engine build %s/%s in the store is not the one the allowlist (%s) pins: the build is %s, the entry says %s (a platform merged into it, removed and imported again with other content, or the entry is out of date)",
			ref.Engine, ref.Build, EnvLocalEngines, got, want)
	}
	if f := writableFile(pkg); f != "" {
		return fmt.Sprintf("engine build %s/%s has a file writable by group or others (%s): a role could change a library or tool of the build for the next start; fix the modes in engine.json and import it again", ref.Engine, ref.Build, f)
	}
	return ""
}

// writableFile is the first file of pkg (any platform or tools platform,
// in key and path order) whose mode lets group or others write it, as
// "<platform>/<path> mode <octal>" ("" when none does). The store sets
// each file's mode from engine.json, and the digest covers it, but nobody
// reads it there.
func writableFile(pkg enginestore.Package) string {
	check := func(prefix string, m map[string][]enginestore.File) string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, f := range m[k] {
				if f.Perm()&0o022 != 0 {
					return fmt.Sprintf("%s%s/%s mode %04o", prefix, k, f.Path, f.Perm())
				}
			}
		}
		return ""
	}
	if s := check("", pkg.Platforms); s != "" {
		return s
	}
	return check("tools/", pkg.Tools)
}

// AllowlistEntry is the allowlist entry that names ref with the digest its
// build has in the store now ("engine/build@sha256:<hex>"); ok is false
// when no entry does (none for ref, or one that pins other content, which
// could not run: removing that build is how it is replaced). The engine
// store's removal refuses such a build (api engineUses). Allowed is set
// once at start, so the answer holds for as long as the scheduler runs.
// Safe on nil.
func (l *LocalLaunch) AllowlistEntry(ref enginestore.Ref) (string, bool) {
	if l == nil || l.Engines == nil {
		return "", false
	}
	pins := l.Pinned
	if pins == nil {
		pins = l.Allowed
	}
	want, ok := pins[ref]
	if !ok {
		return "", false
	}
	p, ok := l.Engines.Get(ref)
	if !ok || "sha256:"+enginestore.BuildDigest(p) != want {
		return "", false
	}
	return ref.Engine + "/" + ref.Build + "@" + want, true
}

// LocalStatus is the allowlist as the status shows it (GET /api/system,
// local_launches): read only.
type LocalStatus struct {
	On       bool   `json:"on"`
	Off      string `json:"off,omitempty"` // why launches are off
	Env      string `json:"env"`
	Platform string `json:"platform,omitempty"`
	Docs     string `json:"docs"`
	// Allowed: each entry, with what stops it now ("" when it may run).
	Allowed []LocalStatusEntry `json:"allowed"`
	// Dropped: the entries dropped at start, with why (KeepMatching).
	Dropped []LocalStatusEntry `json:"dropped"`
	// Entries: for each build of the store with files for Platform, the
	// entry that would allow it as it is now, for comparison only: an
	// entry comes from the operator's own package (engine entry), never
	// from the store a keyless user can import into.
	Entries []string `json:"entries"`
}

// LocalStatusEntry is one allowlist entry in the status.
type LocalStatusEntry struct {
	Entry   string `json:"entry"`
	Refused string `json:"refused,omitempty"`
}

// Status is the allowlist and what it allows now. Safe on nil.
func (l *LocalLaunch) Status() LocalStatus {
	s := LocalStatus{Env: EnvLocalEngines, Docs: LocalDocs, Allowed: []LocalStatusEntry{}, Dropped: []LocalStatusEntry{}, Entries: []string{}}
	s.Off = l.offWords()
	s.On = s.Off == ""
	if l == nil {
		return s
	}
	s.Platform = l.Platform
	s.Dropped = append(s.Dropped, l.dropped...)
	for r, d := range l.Allowed {
		e := LocalStatusEntry{Entry: r.Engine + "/" + r.Build + "@" + d}
		if l.Off == "" {
			e.Refused = l.allows(r)
		} else {
			e.Refused = s.Off
		}
		s.Allowed = append(s.Allowed, e)
	}
	sort.Slice(s.Allowed, func(i, j int) bool { return s.Allowed[i].Entry < s.Allowed[j].Entry })
	if l.Engines != nil {
		for _, p := range l.Engines.List() {
			if e, ok := LocalEntry(l.Engines, p.Ref, l.Platform); ok {
				s.Entries = append(s.Entries, e)
			}
		}
	}
	sort.Strings(s.Entries)
	return s
}

var localKeyRE = regexp.MustCompile(`^[A-Za-z0-9._-]{16,256}$`)

// Check refuses what can never run here, before any file or port is
// taken: the allowlist, the runtime, the key and the placeholders.
func (l *LocalLaunch) Check(g agentproto.GenericSpec) error {
	if why := l.allows(enginestore.Ref{Engine: g.Engine, Build: g.Build}); why != "" {
		return errors.New(why)
	}
	switch {
	case g.Runtime != agentproto.RuntimeProgram:
		return fmt.Errorf("runtime %q: the scheduler's machine runs programs only, never containers", g.Runtime)
	case g.Image != "":
		return errors.New("runtime program takes no image")
	case g.Port != 0:
		return fmt.Errorf("port %d: the port of a role on the scheduler's machine is chosen there", g.Port)
	case g.ShmMiB != 0:
		return errors.New("shm_mib is for runtime container only")
	case g.HealthPath == "" || !strings.HasPrefix(g.HealthPath, "/"):
		return fmt.Errorf("health path %q: a role on the scheduler's machine needs a path starting with /", g.HealthPath)
	case g.APIKey == "" || !localKeyRE.MatchString(g.APIKey):
		return errors.New("the launch has no valid api_key")
	}
	if err := agentproto.CheckRelPath(g.Program); err != nil {
		return fmt.Errorf("program: %v", err)
	}
	if why := localSpecRefusal(g.Args, g.Env, l.storeRoot()); why != "" {
		return errors.New(why)
	}
	if err := placeholder.Check(g.Args, g.Env); err != nil {
		return err
	}
	for i, a := range g.Args {
		if u, _ := placeholder.Scan(a); u.Key {
			return fmt.Errorf("args[%d]: {key} in the args of a role on the scheduler's machine would be in its process list: use {keyfile}, or {key} in env", i)
		}
	}
	return nil
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// storeRoot is the engine store's folder ("" without a store).
func (l *LocalLaunch) storeRoot() string {
	if l == nil || l.Engines == nil {
		return ""
	}
	if r, ok := l.Engines.(interface{ Root() string }); ok {
		return r.Root()
	}
	return ""
}

// Rendered is a local launch's command: the program file, its argv
// (program first) and its env entries (KEY=VALUE, sorted), set over the
// fixed base environment (localBaseEnv): nothing of the scheduler's own
// environment is inherited.
type Rendered struct {
	Program, EngineDir string
	Argv, Env          []string
}

// Render resolves g's program and expands its placeholders for port and
// the key file keyFile. It reads nothing but the store's checks.
func (l *LocalLaunch) Render(g agentproto.GenericSpec, port int, keyFile string) (Rendered, error) {
	if err := l.Check(g); err != nil {
		return Rendered{}, err
	}
	if l.Engines == nil {
		return Rendered{}, errors.New("no engine store")
	}
	prog, dir, err := l.Engines.ProgramPath(enginestore.Ref{Engine: g.Engine, Build: g.Build}, l.Platform, g.Program)
	if err != nil {
		return Rendered{}, fmt.Errorf("%s/%s for the scheduler's platform %s: %w", g.Engine, g.Build, l.Platform, err)
	}
	vals := placeholder.Values{Port: strconv.Itoa(port), Bind: "127.0.0.1", Key: g.APIKey, KeyFile: keyFile, EngineDir: dir}
	if l.ModelsDir != "" && l.FilePath != nil {
		vals.Models = l.ModelsDir
		vals.FilePath = func(rel string) (string, error) {
			p, ok := l.FilePath(rel)
			if !ok {
				return "", fmt.Errorf("%s is not a model file under the scheduler's models folder", rel)
			}
			return p, nil
		}
	} else {
		vals.ModelsWhy = "the scheduler has no models folder"
	}
	r := Rendered{Program: prog, EngineDir: dir, Argv: []string{prog}}
	for _, a := range g.Args {
		x, err := placeholder.Expand(a, vals, false)
		if err != nil {
			return Rendered{}, err
		}
		r.Argv = append(r.Argv, x)
	}
	for k, v := range g.Env {
		x, err := placeholder.Expand(v, vals, false)
		if err != nil {
			return Rendered{}, fmt.Errorf("env %s: %w", k, err)
		}
		r.Env = append(r.Env, k+"="+x)
	}
	sort.Strings(r.Env)
	return r, nil
}

// shareBuildDir gives the roles' group (gid) read and search on the build
// folder that holds engine dir dir, and takes them from everyone else: the
// store makes a build folder 0700 root (its staging folder's mode), so a
// role run as RunAs could not reach its program. The folder becomes
// root:<gid> 0750 (its owner unchanged; any bit for others removed); the
// folders and files below it are 0755 and 0644, or engine.json's modes,
// already. Done when a role starts (StartGeneric), never while rendering
// or planning; nothing is made writable. The kind llama path and the
// release tooling read the store as root and are not affected.
func shareBuildDir(dir string, gid uint32) error {
	build := filepath.Dir(dir)
	fi, err := os.Lstat(build)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("the build folder %s is not a folder", build)
	}
	if err := os.Lchown(build, -1, int(gid)); err != nil {
		return fmt.Errorf("the build folder cannot be given to the roles' group: %v", err)
	}
	if m := fi.Mode().Perm(); m != (m&^0o077)|0o050 {
		if err := os.Chmod(build, (m&^0o077)|0o050); err != nil {
			return fmt.Errorf("the build folder cannot be opened to the roles' group: %v", err)
		}
	}
	return nil
}

// keyFile is the key file of a launch.
func (l *LocalLaunch) keyFile(spec GenericLaunchSpec) string {
	return filepath.Join(l.KeyDir, fmt.Sprintf("%d-%s.key", spec.IID, spec.Role))
}

// StartGeneric starts spec's role here and returns its child: ready when
// its health path answers 200 with the launch key.
func (l *LocalLaunch) StartGeneric(ctx context.Context, spec GenericLaunchSpec) (_ instance.Child, err error) {
	g := spec.Spec
	if err := l.Check(g); err != nil {
		return nil, fmt.Errorf("%s: %v", ReasonNotCapable, err)
	}
	if l.Launcher == nil || l.KeyDir == "" {
		return nil, fmt.Errorf("%s: this scheduler cannot start roles on its own machine", ReasonNotCapable)
	}
	if l.RunAs == nil && localGeteuid() == 0 && !l.rootAsRoot {
		// no helper on that path (wrap): no drop, no no_new_privs, no limits
		return nil, fmt.Errorf("%s: the scheduler runs as root with no user for its roles, so a role would run as root", ReasonNotCapable)
	}
	if err := ctx.Err(); err != nil { // the load was given up before anything was written
		return nil, err
	}
	kf := l.keyFile(spec)
	if err := writeKeyFile(kf, g.APIKey); err != nil {
		return nil, fmt.Errorf("key file: %v", err)
	}
	// From here on every way out but a started child (an error or a panic)
	// removes the key file and counts the role out again.
	var ended func()
	started := false
	defer func() {
		if !started {
			os.Remove(kf)
			if ended != nil {
				ended()
			}
		}
	}()
	if l.RunAs != nil {
		if err := os.Chown(kf, int(l.RunAs.UID), int(l.RunAs.GID)); err != nil {
			return nil, fmt.Errorf("key file: %v", err)
		}
		if err := l.shareProgram(g); err != nil {
			return nil, err
		}
	}
	if ended, err = l.roleStarting(); err != nil {
		ended = nil
		return nil, err
	}
	var rendered Rendered
	var wrap func(argv, env []string) (instance.Wrapped, error)
	if l.wrap("") != nil {
		wrap = func(argv, env []string) (instance.Wrapped, error) { return l.wrap(rendered.EngineDir)(argv, env) }
	}
	mask := func(s string) string { return MaskKeys(s, spec.MaskKeys) }
	done := ended
	ch, err := l.Launcher.Start(instance.StartSpec{
		Profile: spec.Profile, InstanceID: spec.IID, HealthPath: g.HealthPath, HealthKey: g.APIKey,
		Build: func(port int) ([]string, error) {
			r, err := l.Render(g, port, kf)
			if err != nil {
				return nil, err
			}
			rendered = r
			return r.Argv, nil
		},
		Environ:   localBaseEnv(),
		BuildEnv:  func(int) ([]string, error) { return append(rendered.Env, programLibraryPath(rendered.Program)), nil },
		AfterExit: func() { os.Remove(kf); done() },
		MaskLine:  mask,
		RunAs:     l.startRunAs(),
		Wrap:      wrap,
	})
	if err != nil {
		return nil, errors.New(mask(err.Error()))
	}
	started = true
	return ch, nil
}

// programLibraryPath is the one LD_LIBRARY_PATH a role gets, set by core
// (a role's own env may not set it, localEnvRefusal): the program's own
// folder, inside the pinned build, so a packaged program finds the
// libraries next to it and nothing outside the build. A core rule for every
// engine (docs/script-profiles.md "Core rule: LD_LIBRARY_PATH"): every file
// there is listed in engine.json, covered by the digest, and not writable
// by the roles' user.
func programLibraryPath(prog string) string {
	return "LD_LIBRARY_PATH=" + filepath.Dir(prog)
}

// shareProgram opens the build folder of g's program to the roles' group
// (shareBuildDir), before the start.
func (l *LocalLaunch) shareProgram(g agentproto.GenericSpec) error {
	if l.Engines == nil {
		return errors.New("no engine store")
	}
	_, dir, err := l.Engines.ProgramPath(enginestore.Ref{Engine: g.Engine, Build: g.Build}, l.Platform, g.Program)
	if err != nil {
		return fmt.Errorf("%s/%s for the scheduler's platform %s: %w", g.Engine, g.Build, l.Platform, err)
	}
	return shareBuildDir(dir, l.RunAs.GID)
}

// writeKeyFile writes key to path, mode 0600, replacing nothing.
func writeKeyFile(path, key string) error {
	os.Remove(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(key + "\n"); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// localMachine is the scheduler's own machine as a node: the view's local
// node (a local probe, local_probe_cmd), else, with agents, the machine
// itself under the local node name (serverMachine), which a role without
// device memory needs no probe for. ok is false without agents.
func (c *schedCore) localMachine() (core.NodeID, core.Node, bool) {
	if id, ok := c.localNode(); ok {
		return id, c.raw[id], true
	}
	if !c.agents {
		return "", core.Node{}, false
	}
	id, name := c.serverMachine()
	return core.NodeID(id), core.Node{ID: core.NodeID(id), Hostname: name, Local: true, Online: true}, true
}

// nodeOrLocal is c.node(id), or the scheduler's machine when id names it
// and the view has no local node (localMachine).
func (c *schedCore) nodeOrLocal(id core.NodeID) (core.Node, bool) {
	if n, ok := c.node(id); ok {
		return n, true
	}
	if lid, n, ok := c.localMachine(); ok && lid == id {
		return n, true
	}
	return core.Node{}, false
}

// localRoleRefusal says why role of plan may not run on the scheduler's
// machine ("" when it may): only the serving role of a plan that also has
// a role on a node, runtime program, without device memory, from an
// allowed engine build, while the machine is not switched off.
func (c *schedCore) localRoleRefusal(role script.Role, plan script.Plan) string {
	switch {
	case c.serverOff():
		return "the scheduler's machine is switched off (excluded or paused)"
	case role.Runtime != agentproto.RuntimeProgram:
		return "it runs programs only, never containers"
	case role.Needs.DeviceMiB > 0:
		return "it takes only roles without device memory (needs.device_mib 0)"
	case role.Needs.RAMMiB <= 0:
		// the machine's budget counts a role by its ram_mib (hostbudget.go),
		// so a role without one would count as nothing
		return "a role there must state its memory (needs.ram_mib above 0): the machine's budget counts it by that figure"
	case !role.Serves:
		return "only the serving role of a plan may run there"
	case len(plan.Roles) < 2:
		return "the plan needs a role on a node besides it"
	case len(plan.LogMatch) > 0 || plan.OnEnd:
		// the log filter is fed by an agent's log stream (pool/generic.go);
		// this launcher has none, so on_ready would get no lines at every load
		return "learning from the log of a role on the scheduler's machine is not supported: its plan may not have log_match (nor on_end, which reads the same lines)"
	}
	if why := c.local.allows(enginestore.Ref{Engine: role.Engine, Build: role.Build}); why != "" {
		return why
	}
	return localSpecRefusal(role.Args, role.Env, c.local.storeRoot())
}

// roleShortWords is the plan's sentence for a role that does not fit the
// scheduler's machine now.
func (r HostRoom) roleShortWords() string {
	s := fmt.Sprintf("%s has %s MiB available (MemAvailable %s MiB minus %s)", r.Machine, commasInt(max(r.BudgetMiB, 0)), commasInt(r.MemAvailableMiB), r.margin())
	if r.ContainerBound {
		s = fmt.Sprintf("%s has %s MiB available (the scheduler container's memory limit %s MiB less %s MiB it holds, minus %s; less than the host's MemAvailable %s MiB)",
			r.Machine, commasInt(max(r.BudgetMiB, 0)), commasInt(r.ContainerLimitMiB), commasInt(r.ContainerUsedMiB), r.margin(), commasInt(r.MemAvailableMiB))
	}
	if len(r.Held) > 0 {
		var each []string
		for _, h := range r.Held {
			w := fmt.Sprintf("%s up to %s MiB", h.Profile, commasInt(h.MaxMiB))
			switch {
			case !h.Measured:
				w += " (conservative: what it has taken could not be read)"
			case h.TakenMiB > 0:
				w += fmt.Sprintf(", %s MiB already taken", commasInt(h.TakenMiB))
			}
			each = append(each, w)
		}
		s += fmt.Sprintf("; the models hosted there may still take up to %s MiB more (%s)", commasInt(r.HeldMiB), strings.Join(each, "; "))
	}
	return s + fmt.Sprintf("; this role needs %s MiB (ram_mib)", commasInt(r.ThisMiB))
}

// roleNeverWords is the refusal of a role whose ram_mib is more than the
// machine could ever give it.
func (r HostRoom) roleNeverWords() string {
	if r.ContainerCapacity {
		return fmt.Sprintf("%s has at most %s MiB for it (the scheduler container's memory limit %s MiB minus %s); the role needs %s MiB (ram_mib)",
			r.Machine, commasInt(max(r.CapacityMiB, 0)), commasInt(r.ContainerLimitMiB), r.margin(), commasInt(r.ThisMiB))
	}
	return fmt.Sprintf("%s has at most %s MiB for it (MemTotal %s MiB minus %s); the role needs %s MiB (ram_mib)",
		r.Machine, commasInt(max(r.CapacityMiB, 0)), commasInt(r.MemTotalMiB), r.margin(), commasInt(r.ThisMiB))
}

// localFacts is the scheduler's own machine as a script sees it (R4),
// while the scheduler has a local launcher (Options.Local: always with
// agents, cmd/llm-scheduler) and the machine is not switched off. Its platform is the scheduler's key, its
// engine sets the allowed builds of the store whose files for that key are
// the pinned ones, its free_ram_mib the memory budget there less what the
// loads hosted there may still take (-1 when not read); it has no device
// memory. With launches off (the default: no allowlist) it is reported all
// the same, with launches_off saying why and no engine sets.
func (c *schedCore) localFacts() (script.NodeFacts, bool) {
	id, n, ok := c.localMachine()
	if !ok || c.local == nil || c.serverOff() {
		return script.NodeFacts{}, false
	}
	room := c.localRoleRoom("", 0, nil)
	free := int64(-1)
	if room.Known && room.Unchecked == "" {
		free = int64(max(room.BudgetMiB-room.HeldMiB, 0))
	}
	f := script.NodeFacts{ID: string(id), Name: c.serverName(), Platform: c.local.Platform, Tier: strconv.Itoa(n.Priority), Local: true,
		FreeRAMMiB: free, FreeRAMMiBIfEvicted: free, LinkMBs: n.LinkMBs, LaunchesOff: c.local.offWords()}
	if f.LaunchesOff != "" {
		return f, true
	}
	f.Capabilities = []string{agentproto.CapGenericLaunch}
	for r := range c.local.Allowed {
		if c.local.allows(r) == "" {
			f.EngineSets = append(f.EngineSets, script.EngineRef{Engine: r.Engine, Build: r.Build})
		}
	}
	sort.Slice(f.EngineSets, func(i, j int) bool {
		a, b := f.EngineSets[i], f.EngineSets[j]
		return a.Engine < b.Engine || a.Engine == b.Engine && a.Build < b.Build
	})
	return f, true
}
