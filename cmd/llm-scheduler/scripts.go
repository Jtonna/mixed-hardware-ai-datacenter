package main

import (
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// envToolsPlatform overrides the platform key of the tools a profile script
// probes with (tools/<platform>/ of an engine package); default the
// machine's own, for example linux-x86_64 (scheduler.DefaultToolsPlatform).
const envToolsPlatform = "LLM_SCHEDULER_TOOLS_PLATFORM"

// The probe sandbox's settings (docs/script-profiles.md "What runs on the
// scheduler machine").
const (
	envProbeUID       = "LLM_SCHEDULER_PROBE_UID"        // default 64999
	envProbeGID       = "LLM_SCHEDULER_PROBE_GID"        // default 64999
	envProbeMemoryMiB = "LLM_SCHEDULER_PROBE_MEMORY_MIB" // default 2048
	// envProbeMemoryMaxMiB is the most a probe call may ask for
	// (probe(..., memory_mib=)); default the cap above, so none can raise it
	envProbeMemoryMaxMiB = "LLM_SCHEDULER_PROBE_MEMORY_MAX_MIB"
)

// scriptDeps is what kind: script profiles run against: the engine store,
// the model files under modelsDir and the tools platform.
func scriptDeps(engines enginestore.Store, modelsDir, toolsPlatform string) scheduler.ScriptDeps {
	path := func(rel string) (string, bool) { return modelFile(modelsDir, rel) }
	return scheduler.ScriptDeps{
		Engines:       engines,
		ToolsPlatform: toolsPlatform,
		FilePath:      path,
		FileSize: func(rel string) (int64, bool) {
			full, ok := path(rel)
			if !ok {
				return 0, false
			}
			st, err := os.Stat(full)
			if err != nil {
				return 0, false
			}
			return st.Size(), true
		},
	}
}

// modelFile is the real path of the regular file rel names under
// modelsDir: a clean relative path (no absolute path, no "..", no
// backslash), every symbolic link resolved, and the result still inside the
// models folder (itself resolved). A link that points out of the folder, a
// folder or a missing file is refused.
func modelFile(modelsDir, rel string) (string, bool) {
	if modelsDir == "" || rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\\") {
		return "", false
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.VolumeName(clean) != "" {
		return "", false
	}
	root, err := filepath.EvalSymlinks(modelsDir)
	if err != nil {
		return "", false
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, clean))
	if err != nil {
		return "", false
	}
	if real, err = filepath.Abs(real); err != nil {
		return "", false
	}
	in, err := filepath.Rel(root, real)
	if err != nil || in == "." || in == ".." || strings.HasPrefix(in, ".."+string(filepath.Separator)) || filepath.IsAbs(in) {
		return "", false
	}
	st, err := os.Lstat(real)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	return real, true
}

// probeSandbox is the probe sandbox from the environment: its uid, gid and
// memory cap, the development switch, and the folders the sandbox uid must
// not be able to write to.
func probeSandbox(cfg *config.Config, engDir string, log *slog.Logger) scheduler.ProbeSandbox {
	num := func(name string, def int64) int64 {
		v := os.Getenv(name)
		if v == "" {
			return def
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			log.Error("ignored: must be a positive whole number; the default is used", "env", name, "value", v, "default", def)
			return def
		}
		return n
	}
	sb := scheduler.ProbeSandbox{
		UID:            int(num(envProbeUID, scheduler.DefaultProbeUID)),
		GID:            int(num(envProbeGID, scheduler.DefaultProbeGID)),
		MemoryMiB:      num(envProbeMemoryMiB, scheduler.DefaultProbeMemoryMiB),
		MemoryMaxMiB:   num(envProbeMemoryMaxMiB, num(envProbeMemoryMiB, scheduler.DefaultProbeMemoryMiB)),
		UnsandboxedDev: os.Getenv(scheduler.EnvProbeUnsandboxedDev) == "1",
		ProtectedDirs:  []string{cfg.DataDir, cfg.HistoryDir, cfg.ChildLogDir, cfg.ModelsDir, engDir, cfg.ProgramsDir},
		Logger:         log,
	}
	mode := scheduler.ProbeSandboxMode(sb)
	if sb.UnsandboxedDev {
		log.Warn("probe development switch is on: profile script tools may run WITHOUT the sandbox", "env", scheduler.EnvProbeUnsandboxedDev, "mode", mode)
	} else {
		log.Info("probe sandbox", "mode", mode, "uid", sb.UID, "gid", sb.GID, "memory_mib", sb.MemoryMiB, "memory_max_mib", sb.MemoryMaxMiB)
	}
	return sb
}

// localLaunch is what runs a script plan's serving role on this machine
// (scheduler/locallaunch.go): the same child launcher as kind llama
// children, programs from the engine store for this machine's platform key
// (LLM_SCHEDULER_LOCAL_PLATFORM, default scheduler-<tools platform>), and
// only the engine builds the allowlist in this process's environment
// (LLM_SCHEDULER_LOCAL_ENGINES) pins by name and digest. Off by default:
// an empty, unset or malformed allowlist allows nothing. It is read here,
// once, and never from the API or the config.
//
// Run as root (the scheduler's container), the roles run as their own
// user and group (LLM_SCHEDULER_LOCAL_UID and _GID, default 64998), never
// the probe sandbox's (probeUID). Not run as root, local launches are off:
// a role could not be dropped to another user.
// geteuid is os.Geteuid (a test sets another).
var geteuid = os.Geteuid

// prepareLocal is (*scheduler.LocalLaunch).Prepare; tests replace it to
// reach the outcomes a test container cannot produce (no PID namespace of
// its own).
var prepareLocal = (*scheduler.LocalLaunch).Prepare

// off are reasons found before (the data folder, the memory limit): the
// first non-empty one turns local launches off when there is an allowlist,
// logged once here, before anything says they may run.
func localLaunch(launcher instance.Launcher, engines enginestore.Store, modelsDir, keyDir string, probeUID, probeGID int, log *slog.Logger, off ...string) *scheduler.LocalLaunch {
	l := &scheduler.LocalLaunch{Launcher: launcher, Engines: engines, Platform: envOr(scheduler.EnvLocalPlatform, scheduler.DefaultLocalPlatform()),
		ModelsDir: modelsDir, FilePath: func(rel string) (string, bool) { return modelFile(modelsDir, rel) }, KeyDir: keyDir}
	if geteuid() == 0 {
		id := func(name string) uint32 {
			v := os.Getenv(name)
			if v == "" {
				return scheduler.DefaultLocalUID
			}
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil || n == 0 {
				log.Error("ignored: must be a positive whole number; the default is used", "env", name, "value", v, "default", scheduler.DefaultLocalUID)
				return scheduler.DefaultLocalUID
			}
			return uint32(n)
		}
		l.RunAs = &instance.Credential{UID: id(scheduler.EnvLocalUID), GID: id(scheduler.EnvLocalGID)}
		switch {
		case int(l.RunAs.UID) == probeUID:
			log.Error("the roles' user is the probe sandbox's; local launches are off", "env", scheduler.EnvLocalUID, "uid", l.RunAs.UID)
			l.Off = "the roles' user (" + scheduler.EnvLocalUID + ") is the probe sandbox's"
		case int(l.RunAs.GID) == probeGID:
			// a shared group would let a role reach what the probe's group may
			log.Error("the roles' group is the probe sandbox's; local launches are off", "env", scheduler.EnvLocalGID, "gid", l.RunAs.GID)
			l.Off = "the roles' group (" + scheduler.EnvLocalGID + ") is the probe sandbox's"
		}
	}
	allowed, err := scheduler.ParseLocalEngines(os.Getenv(scheduler.EnvLocalEngines))
	if err != nil {
		log.Error("the allowlist of engine builds for this machine is malformed; local launches are off", "env", scheduler.EnvLocalEngines, "err", err)
		// Off, not an empty list: the status must say malformed, not "none allowed"
		l.Off = "the allowlist (" + scheduler.EnvLocalEngines + ") is malformed: " + err.Error()
		l.Pinned = maps.Clone(allowed) // every entry that parsed still keeps its build from removal
		return l
	}
	if len(allowed) == 0 {
		log.Info("local launches are off: no engine build may run script roles on this machine", "env", scheduler.EnvLocalEngines)
		return l
	}
	// Before any reason below turns launches off: a pin keeps its build
	// from removal (AllowlistEntry) whatever stops launches now.
	l.Pinned = maps.Clone(allowed)
	for _, why := range off {
		if why != "" && l.Off == "" {
			log.Error("local launches are off: "+why, "env", scheduler.EnvLocalEngines)
			l.Off = why
			return l
		}
	}
	if geteuid() != 0 {
		// without root there is no drop: a role would run as this process's
		// user, able to write its database, key folder and logs
		log.Error("local launches are off: the scheduler does not run as root, so it cannot run roles as their own user", "env", scheduler.EnvLocalEngines)
		l.Off = "the scheduler does not run as root, so it cannot run roles as their own user (" + scheduler.EnvLocalUID + ")"
		return l
	}
	if err := prepareLocal(l); errors.Is(err, scheduler.ErrNoOwnPIDNamespace) {
		log.Error("local launches are off: "+err.Error(), "env", scheduler.EnvLocalEngines)
		l.Off = err.Error()
		return l
	} else if err != nil {
		log.Error("the key folder for roles on this machine is not usable; local launches are off", "dir", keyDir, "err", err)
		l.Off = "the key folder for roles there is not usable"
	}
	l.Allowed = allowed
	if dropped := l.KeepMatching(); len(dropped) > 0 {
		log.Warn("allowlist entries dropped at start: the store does not hold them as pinned", "env", scheduler.EnvLocalEngines, "platform", l.Platform, "entries", strings.Join(dropped, "; "))
	}
	if len(l.Allowed) == 0 {
		log.Warn("local launches are off: no allowlist entry matches the store", "env", scheduler.EnvLocalEngines)
		return l
	}
	st := l.Status()
	var on, refused []string
	for _, e := range st.Allowed {
		if e.Refused == "" {
			on = append(on, e.Entry)
		} else {
			refused = append(refused, e.Entry+": "+e.Refused)
		}
	}
	if len(refused) > 0 {
		log.Warn("allowlisted engine builds this machine cannot run as the store is now", "platform", l.Platform, "entries", strings.Join(refused, "; "))
	}
	user := "this process's user"
	if l.RunAs != nil {
		user = "uid " + strconv.FormatUint(uint64(l.RunAs.UID), 10) + " gid " + strconv.FormatUint(uint64(l.RunAs.GID), 10)
	}
	log.Warn("script roles may run on this machine", "as", user, "platform", l.Platform, "entries", strings.Join(on, ", "))
	return l
}
