package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/placeholder"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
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
//   - bound to 127.0.0.1 ({bind}), as the local llama-server is: nothing on
//     the network reaches it, no container is started and no port is
//     published, so the machine's firewall is never involved;
//   - the program is a verified file of the scheduler's own engine store,
//     for the scheduler's own platform key (LocalPlatform), never fetched;
//   - its placeholders are expanded by the agent's own package
//     (internal/agent/placeholder); {key} is refused in args (the process
//     list), {keyfile} is a 0600 file under KeyDir removed once the process
//     ends; the health polls and the proxy send the launch key.
//
// It runs only engine builds named in the operator's allowlist (Allowed),
// read at start from the environment or a file on disk, never from the
// API or a config import: an empty allowlist refuses every such plan.

// The local launch settings (environment of the scheduler's machine).
const (
	// EnvLocalPlatform is the scheduler's own platform key; default
	// DefaultLocalPlatform().
	EnvLocalPlatform = "LLM_SCHEDULER_LOCAL_PLATFORM"
	// EnvLocalEngineBuilds lists the engine builds a role may run from on
	// the scheduler's machine: "engine/build", comma or space separated.
	EnvLocalEngineBuilds = "LLM_SCHEDULER_LOCAL_ENGINE_BUILDS"
	// EnvLocalEngineBuildsFile names a file with more of them, one per
	// line ('#' starts a comment).
	EnvLocalEngineBuildsFile = "LLM_SCHEDULER_LOCAL_ENGINE_BUILDS_FILE"
)

// DefaultLocalPlatform is the scheduler machine's platform key:
// "scheduler-" and its tools platform (for example
// scheduler-linux-x86_64). No node has such a key, so a package's files
// for it are only ever run here.
func DefaultLocalPlatform() string { return "scheduler-" + DefaultToolsPlatform() }

// LocalLaunch starts a script plan's serving role on the scheduler's
// machine (Options.Local).
type LocalLaunch struct {
	// Launcher is the scheduler's child launcher (Options.Launcher).
	Launcher instance.Launcher
	// Engines is the scheduler's engine store; Platform its own key.
	Engines  enginestore.Store
	Platform string
	// Allowed are the engine builds roles may run from here.
	Allowed map[enginestore.Ref]bool
	// ModelsDir is the scheduler's models folder ({models}); FilePath
	// resolves {file:<rel>} inside it (ScriptDeps.FilePath).
	ModelsDir string
	FilePath  func(rel string) (string, bool)
	// KeyDir holds the key files ({keyfile}), mode 0700; emptied by
	// Prepare.
	KeyDir string
}

// ParseLocalBuilds reads an allowlist: "engine/build" entries separated by
// commas, spaces or new lines; '#' starts a comment. A malformed entry is
// an error (the whole list is then refused by the caller).
func ParseLocalBuilds(text string) (map[enginestore.Ref]bool, error) {
	out := map[enginestore.Ref]bool{}
	for _, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		for _, f := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\r' }) {
			eng, build, ok := strings.Cut(f, "/")
			if !ok || !enginestore.ValidName(eng) || !enginestore.ValidName(build) {
				return nil, fmt.Errorf("%q is not engine/build", f)
			}
			out[enginestore.Ref{Engine: eng, Build: build}] = true
		}
	}
	return out, nil
}

// KeepPresent drops from Allowed every build that has no files for
// Platform in the store now, and returns them ("engine/build"). Called once
// at start: a build imported, or a platform merged into a build, later
// (both are keyless API writes) is not allowed until the next start,
// whatever the allowlist names. The files of a build's platform never
// change once in the store, and every start checks them (ProgramPath).
func (l *LocalLaunch) KeepPresent() []string {
	var dropped []string
	for r := range l.Allowed {
		p, ok := enginestore.Package{}, false
		if l.Engines != nil {
			p, ok = l.Engines.Get(r)
		}
		if _, has := p.Platforms[l.Platform]; !ok || !has {
			delete(l.Allowed, r)
			dropped = append(dropped, r.Engine+"/"+r.Build)
		}
	}
	sort.Strings(dropped)
	return dropped
}

// Prepare makes KeyDir and removes what a previous run left in it.
func (l *LocalLaunch) Prepare() error {
	if l.KeyDir == "" {
		return errors.New("no key folder")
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
	return os.Chmod(l.KeyDir, 0o700)
}

// allows says why ref may not run here ("" when it may).
func (l *LocalLaunch) allows(ref enginestore.Ref) string {
	if l == nil {
		return "this scheduler runs no roles on its own machine"
	}
	if len(l.Allowed) == 0 {
		return fmt.Sprintf("no engine build may run on the scheduler's machine: its allowlist (%s or %s) is empty", EnvLocalEngineBuilds, EnvLocalEngineBuildsFile)
	}
	if !l.Allowed[ref] {
		return fmt.Sprintf("engine build %s/%s is not in the scheduler machine's allowlist (%s or %s)", ref.Engine, ref.Build, EnvLocalEngineBuilds, EnvLocalEngineBuildsFile)
	}
	return ""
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
	for k := range g.Env {
		if !envNameRE.MatchString(k) {
			return fmt.Errorf("env name %q is not a variable name", k)
		}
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

// Rendered is a local launch's command: the program file, its argv
// (program first) and its env entries (KEY=VALUE, sorted), set over the
// scheduler's own scrubbed environment as a llama child's are.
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

// keyFile is the key file of a launch.
func (l *LocalLaunch) keyFile(spec GenericLaunchSpec) string {
	return filepath.Join(l.KeyDir, fmt.Sprintf("%d-%s.key", spec.IID, spec.Role))
}

// StartGeneric starts spec's role here and returns its child: ready when
// its health path answers 200 with the launch key.
func (l *LocalLaunch) StartGeneric(_ context.Context, spec GenericLaunchSpec) (instance.Child, error) {
	g := spec.Spec
	if err := l.Check(g); err != nil {
		return nil, fmt.Errorf("%s: %v", ReasonNotCapable, err)
	}
	if l.Launcher == nil || l.KeyDir == "" {
		return nil, fmt.Errorf("%s: this scheduler cannot start roles on its own machine", ReasonNotCapable)
	}
	kf := l.keyFile(spec)
	if err := writeKeyFile(kf, g.APIKey); err != nil {
		return nil, fmt.Errorf("key file: %v", err)
	}
	var rendered Rendered
	mask := func(s string) string { return MaskKeys(s, spec.MaskKeys) }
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
		BuildEnv:  func(int) ([]string, error) { return rendered.Env, nil },
		AfterExit: func() { os.Remove(kf) },
		MaskLine:  mask,
	})
	if err != nil {
		os.Remove(kf)
		return nil, errors.New(mask(err.Error()))
	}
	return ch, nil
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
	case !role.Serves:
		return "only the serving role of a plan may run there"
	case len(plan.Roles) < 2:
		return "the plan needs a role on a node besides it"
	}
	if why := c.local.allows(enginestore.Ref{Engine: role.Engine, Build: role.Build}); why != "" {
		return why
	}
	return ""
}

// roleShortWords is the plan's sentence for a role that does not fit the
// scheduler's machine now.
func (r HostRoom) roleShortWords() string {
	s := fmt.Sprintf("%s has %s MiB available (MemAvailable %s MiB minus %s)", r.Machine, commasInt(max(r.BudgetMiB, 0)), commasInt(r.MemAvailableMiB), r.margin())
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
	return fmt.Sprintf("%s has at most %s MiB for it (MemTotal %s MiB minus %s); the role needs %s MiB (ram_mib)",
		r.Machine, commasInt(max(r.CapacityMiB, 0)), commasInt(r.MemTotalMiB), r.margin(), commasInt(r.ThisMiB))
}

// localFacts is the scheduler's own machine as a script sees it (R4): only
// while it can take a role (Options.Local set, the machine not switched
// off). Its platform is the scheduler's key, its engine sets the allowed
// builds of the store that have files for that key, its free_ram_mib the
// memory budget there less what the loads hosted there may still take (-1
// when not read); it has no device memory.
func (c *schedCore) localFacts() (script.NodeFacts, bool) {
	id, n, ok := c.localMachine()
	if !ok || c.local == nil || c.serverOff() {
		return script.NodeFacts{}, false
	}
	room := c.localRoom("", 0, nil)
	free := int64(-1)
	if room.Known {
		free = int64(max(room.BudgetMiB-room.HeldMiB, 0))
	}
	f := script.NodeFacts{ID: string(id), Name: c.serverName(), Platform: c.local.Platform, Tier: strconv.Itoa(n.Priority), Local: true,
		FreeRAMMiB: free, FreeRAMMiBIfEvicted: free, LinkMBs: n.LinkMBs, Capabilities: []string{agentproto.CapGenericLaunch}}
	if c.local.Engines != nil {
		for _, p := range c.local.Engines.List() {
			if _, has := p.Platforms[c.local.Platform]; has && c.local.Allowed[p.Ref] {
				f.EngineSets = append(f.EngineSets, script.EngineRef{Engine: p.Ref.Engine, Build: p.Ref.Build})
			}
		}
	}
	return f, true
}
