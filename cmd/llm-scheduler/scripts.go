package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"sort"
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
)

// scriptDeps is what kind: script profiles run against: the engine store,
// the model files under modelsDir and the tools platform.
func scriptDeps(engines enginestore.Store, modelsDir, toolsPlatform string) scheduler.ScriptDeps {
	path := func(rel string) (string, bool) { return modelFile(modelsDir, rel) }
	return scheduler.ScriptDeps{
		Engines:       engines,
		ToolsPlatform: toolsPlatform,
		FilePath:      path,
		FileSizeMiB: func(rel string) (int64, bool) {
			full, ok := path(rel)
			if !ok {
				return 0, false
			}
			st, err := os.Stat(full)
			if err != nil {
				return 0, false
			}
			return (st.Size() + (1<<20 - 1)) >> 20, true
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
		UnsandboxedDev: os.Getenv(scheduler.EnvProbeUnsandboxedDev) == "1",
		ProtectedDirs:  []string{cfg.DataDir, cfg.HistoryDir, cfg.ChildLogDir, cfg.ModelsDir, engDir, cfg.ProgramsDir},
		Logger:         log,
	}
	mode := scheduler.ProbeSandboxMode(sb)
	if sb.UnsandboxedDev {
		log.Warn("probe development switch is on: profile script tools may run WITHOUT the sandbox", "env", scheduler.EnvProbeUnsandboxedDev, "mode", mode)
	} else {
		log.Info("probe sandbox", "mode", mode, "uid", sb.UID, "gid", sb.GID, "memory_mib", sb.MemoryMiB)
	}
	return sb
}

// localLaunch is what runs a script plan's serving role on this machine
// (scheduler/locallaunch.go): the same child launcher as kind llama
// children, programs from the engine store for this machine's platform key
// (LLM_SCHEDULER_LOCAL_PLATFORM, default scheduler-<tools platform>), and
// only the engine builds of the allowlist in the environment
// (LLM_SCHEDULER_LOCAL_ENGINE_BUILDS) and the file it names
// (LLM_SCHEDULER_LOCAL_ENGINE_BUILDS_FILE). An empty or unreadable
// allowlist allows nothing; it is never read from the API.
func localLaunch(launcher instance.Launcher, engines enginestore.Store, modelsDir, keyDir string, log *slog.Logger) *scheduler.LocalLaunch {
	l := &scheduler.LocalLaunch{Launcher: launcher, Engines: engines, Platform: envOr(scheduler.EnvLocalPlatform, scheduler.DefaultLocalPlatform()),
		ModelsDir: modelsDir, FilePath: func(rel string) (string, bool) { return modelFile(modelsDir, rel) }, KeyDir: keyDir,
		Allowed: map[enginestore.Ref]bool{}}
	text := os.Getenv(scheduler.EnvLocalEngineBuilds)
	if f := os.Getenv(scheduler.EnvLocalEngineBuildsFile); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			log.Error("the allowlist of engine builds for this machine cannot be read; none is allowed", "env", scheduler.EnvLocalEngineBuildsFile, "file", f, "err", err)
			return l
		}
		text += "\n" + string(b)
	}
	allowed, err := scheduler.ParseLocalBuilds(text)
	if err != nil {
		log.Error("the allowlist of engine builds for this machine is malformed; none is allowed", "env", scheduler.EnvLocalEngineBuilds, "err", err)
		return l
	}
	if err := l.Prepare(); err != nil {
		log.Error("the key folder for roles on this machine is not usable; none may run here", "dir", keyDir, "err", err)
		return l
	}
	l.Allowed = allowed
	if dropped := l.KeepPresent(); len(dropped) > 0 {
		log.Warn("allowlisted engine builds without files for this machine's platform in the store at start are not allowed until the next start", "platform", l.Platform, "builds", strings.Join(dropped, ", "))
	}
	var names []string
	for r := range allowed {
		names = append(names, r.Engine+"/"+r.Build)
	}
	sort.Strings(names)
	if len(names) == 0 {
		log.Info("no engine build may run script roles on this machine (empty allowlist)", "env", scheduler.EnvLocalEngineBuilds)
	} else {
		log.Warn("script roles may run on this machine, as this process's user", "platform", l.Platform, "builds", strings.Join(names, ", "))
	}
	return l
}
