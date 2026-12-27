package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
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
	// FileSizeMiB is a catalog model file's size in MiB, by its path
	// relative to the models folder; FilePath its path on this machine
	// (for {file:<rel>} in probe arguments). nil: no files.
	FileSizeMiB func(rel string) (int64, bool)
	FilePath    func(rel string) (string, bool)
	// ToolsPlatform is the platform key of this machine's tools
	// (tools/<platform>/ of a package); "" : DefaultToolsPlatform().
	ToolsPlatform string
	// Limits bound one script run (zero: the runtime's defaults).
	Limits script.Limits
	// ProbeTimeout bounds one probe (zero: 30 s); the run's own wall-clock
	// limit bounds it too.
	ProbeTimeout time.Duration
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
		Platforms: map[string][]string{}, Lib: map[string][]byte{}}
	for plat, files := range pkg.Platforms {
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
	deps ScriptDeps
}

func (h *probeHost) Nodes() []script.NodeFacts { return nil }
func (h *probeHost) Engines() script.Engines   { return storeEngines{st: h.deps.Engines} }
func (h *probeHost) FileSizeMiB(rel string) (int64, bool) {
	if h.deps.FileSizeMiB == nil {
		return 0, false
	}
	return h.deps.FileSizeMiB(rel)
}

// fileToken is a file token of the script runtime in a probe argument.
var fileToken = regexp.MustCompile(`\{file:([^{}]+)\}`)

// Probe runs tool of the engine build on this machine with args (file
// tokens replaced by the files' real paths) and returns its stdout.
func (h *probeHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	if h.deps.Engines == nil {
		return nil, errors.New("no engine store is configured")
	}
	plat := h.deps.ToolsPlatform
	if plat == "" {
		plat = DefaultToolsPlatform()
	}
	bin, err := h.deps.Engines.ToolPath(enginestore.Ref{Engine: engine, Build: build}, plat, tool)
	if err != nil {
		return nil, fmt.Errorf("tool %s of %s/%s for platform %s: %v", tool, engine, build, plat, err)
	}
	real := make([]string, len(args))
	for i, a := range args {
		var bad error
		real[i] = fileToken.ReplaceAllStringFunc(a, func(tok string) string {
			rel := fileToken.FindStringSubmatch(tok)[1]
			if h.deps.FilePath == nil {
				bad = fmt.Errorf("no model files are known here (%s)", rel)
				return tok
			}
			p, ok := h.deps.FilePath(rel)
			if !ok {
				bad = fmt.Errorf("model file %s is not in the catalog", rel)
				return tok
			}
			return p
		})
		if bad != nil {
			return nil, bad
		}
	}
	limit := h.deps.ProbeTimeout
	if limit <= 0 {
		limit = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, real...)
	var out limitedBuffer
	out.max = script.MaxProbeOutput + 1
	var stderr limitedBuffer
	stderr.max = 4096
	cmd.Stdout, cmd.Stderr = &out, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("tool %s did not finish within %s", tool, limit)
		}
		msg := bytes.TrimSpace(stderr.b.Bytes())
		if len(msg) > 0 {
			return nil, fmt.Errorf("tool %s: %v: %s", tool, err, msg)
		}
		return nil, fmt.Errorf("tool %s: %v", tool, err)
	}
	return out.b.Bytes(), nil
}

// limitedBuffer keeps at most max bytes and drops the rest (the runtime
// refuses output above its own limit).
type limitedBuffer struct {
	b   bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.b.Len(); room > 0 {
		if len(p) > room {
			l.b.Write(p[:room])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}

var _ io.Writer = (*limitedBuffer)(nil)

// runHost is the host of one run: its node facts, and the shared part
// (engines, files, cached probes).
type runHost struct {
	nodes  []script.NodeFacts
	shared script.Host
}

func (h runHost) Nodes() []script.NodeFacts            { return h.nodes }
func (h runHost) Engines() script.Engines              { return h.shared.Engines() }
func (h runHost) FileSizeMiB(rel string) (int64, bool) { return h.shared.FileSizeMiB(rel) }
func (h runHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	return h.shared.Probe(ctx, engine, build, tool, args)
}
