package scheduler

import (
	"context"
	"runtime"
	"sort"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The host a profile script runs against (internal/script Host). Node facts
// are a copy the core made inside its loop (scriptNodes); engines come from
// the engine store; file sizes from the model catalog; a probe runs a tool
// of an engine package on this machine. The script itself runs off the
// loop (effScriptRun), so a slow or broken script never stalls scheduling.

// ScriptDeps are what profile scripts need from the rest of Potluck
// (Options.Scripts). The zero value runs scripts with no engines and no
// model files: every engine() call fails, so kind: script profiles are
// refused with the script's own message.
type ScriptDeps struct {
	// Engines is the engine store (enginestore.Dir). nil: no engines.
	Engines enginestore.Store
	// FileSize is a catalog model file's size in bytes, by its path
	// relative to the models folder; FilePath its path on this machine
	// (for {file:<rel>} in probe arguments). nil: no files.
	FileSize func(rel string) (int64, bool)
	FilePath func(rel string) (string, bool)
	// ToolsPlatform is the platform key of this machine's tools
	// (tools/<platform>/ of a package); "" : DefaultToolsPlatform().
	ToolsPlatform string
	// Limits bound one script run (zero: the runtime's defaults).
	Limits script.Limits
	// ProbeTimeout bounds one probe (zero: 30 s); the run's own wall-clock
	// limit bounds it too.
	ProbeTimeout time.Duration
	// Sandbox is how probe tools are held (probe_sandbox.go).
	Sandbox ProbeSandbox
}

// DefaultToolsPlatform is the tools platform key of this machine:
// <os>-<arch> with the architecture spelled as engine packages spell it
// (x86_64, aarch64), for example linux-x86_64.
func DefaultToolsPlatform() string {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	return runtime.GOOS + "-" + arch
}

// storeEngines adapts the engine store to script.Engines.
type storeEngines struct{ st enginestore.Store }

func (e storeEngines) Engine(name, build string) (script.Engine, bool) {
	if e.st == nil {
		return script.Engine{}, false
	}
	ref := enginestore.Ref{Engine: name, Build: build}
	if build == "" {
		a, ok := e.st.Active(name)
		if !ok {
			return script.Engine{}, false
		}
		ref = a
	}
	pkg, ok := e.st.Get(ref)
	if !ok {
		return script.Engine{}, false
	}
	return engineOf(pkg), true
}

// engineOf is a package as a script sees it.
func engineOf(pkg enginestore.Package) script.Engine {
	out := script.Engine{Name: pkg.Engine, Build: pkg.Build, Runtime: pkg.Runtime, Image: pkg.Image,
		Platforms: map[string][]string{}, Lib: map[string][]byte{}, Digests: map[string]string{}}
	for plat, files := range pkg.Platforms {
		out.Digests[plat], _ = enginestore.PlatformDigest(pkg, plat)
		var paths []string
		for _, f := range files {
			paths = append(paths, f.Path)
		}
		sort.Strings(paths)
		out.Platforms[plat] = paths
	}
	for name, src := range pkg.Lib {
		out.Lib[name] = src
	}
	return out
}

// probeHost is the part of the script host that outlives one run: engines,
// files and probes. CacheProbes wraps it once, so probe results are kept
// across runs; each run adds its own node facts (runHost).
type probeHost struct {
	deps       ScriptDeps
	probeState // probe.go: failure backoff, sandbox check
}

func (h *probeHost) Nodes() []script.NodeFacts { return nil }
func (h *probeHost) Engines() script.Engines   { return storeEngines{st: h.deps.Engines} }
func (h *probeHost) FileSize(rel string) (int64, bool) {
	if h.deps.FileSize == nil {
		return 0, false
	}
	return h.deps.FileSize(rel)
}

// runHost is the host of one run: its node facts, and the shared part
// (engines, files, cached probes).
type runHost struct {
	nodes  []script.NodeFacts
	shared script.Host
	place  *placeInput // scriptplace.go: what fleet.place decides on
	// s runs asynchronous and helper probes (probehelpers.go; nil: none);
	// mayStart: this run is a request's, which may start helpers (a plan's
	// never does); profile is the profile whose script runs.
	s        *Scheduler
	mayStart bool
	profile  string
	trace    string // the key of the queue entry the run is for (trace.go); "" for a plan check
	// measures are the rows fleet.measured() reads, reads records them
	// (measure.go); nil: none, not recorded.
	measures measureSnap
	reads    *readLog
}

func (h runHost) Nodes() []script.NodeFacts         { return h.nodes }
func (h runHost) Engines() script.Engines           { return h.shared.Engines() }
func (h runHost) FileSize(rel string) (int64, bool) { return h.shared.FileSize(rel) }
func (h runHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	return h.shared.Probe(ctx, engine, build, tool, args)
}
