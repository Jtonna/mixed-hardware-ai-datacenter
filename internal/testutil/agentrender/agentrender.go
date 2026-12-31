// Package agentrender runs launch requests through the real agent launch
// manager (internal/agent/launch) with fakes for the machine, and returns
// the process each would start: program, argv and environment. Nothing is
// started. Tests use it to compare two launch paths as a node would run
// them (examples/engines/llama, internal/e2e).
package agentrender

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/enginesets"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/launch"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

const (
	// Release is the release of every rendered launch (set by Launch).
	Release = "0.0.0-render"
	// Port is every launch's port: the host port, the worker port and the
	// one-port engine range, so every path names the same port.
	Port = 50150
)

// Node is one fake node: its id, the address its agent binds launches to,
// the device it reports (none: Name ""), whether it starts launches with
// CUDA_DEVICE_ORDER and its LD_LIBRARY_PATH.
type Node struct {
	ID, Bind    string
	Device      agentproto.Device
	CUDA        bool
	LibraryPath string
}

// Started is what the manager handed the runner, with the node's folders
// written as <root> and forward slashes.
type Started struct {
	Program string // the program file's name
	Args    []string
	Env     []string
}

type captureRunner struct {
	mu   sync.Mutex
	last runner.Spec
}

type idleProc struct{ unit string }

func (p idleProc) Unit() string        { return p.unit }
func (idleProc) PID() int              { return 4242 }
func (idleProc) Signal(osx.Sig) error  { return nil }
func (idleProc) Done() <-chan struct{} { return nil }
func (idleProc) Exit() runner.Exit     { return runner.Exit{} }

func (r *captureRunner) Kind() string                                               { return "child" }
func (r *captureRunner) Survives() bool                                             { return false }
func (r *captureRunner) Stop(context.Context, string) error                         { return nil }
func (r *captureRunner) List(context.Context, string) ([]string, error)             { return nil, nil }
func (r *captureRunner) Adopt(context.Context, string, string) (runner.Proc, error) { return nil, nil }
func (r *captureRunner) Start(_ context.Context, s runner.Spec) (runner.Proc, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = s
	return idleProc{s.Unit}, nil
}

type fakeGate struct{}

func (fakeGate) Paused() bool               { return false }
func (fakeGate) Release() string            { return Release }
func (fakeGate) ProgramsReady() bool        { return true }
func (fakeGate) ModelSourceReachable() bool { return true }
func (fakeGate) WaitDevicesRead() string    { return "" }

type fakePrograms struct{ dir string }

func (p fakePrograms) Path(name string) (string, bool) { return filepath.Join(p.dir, name), true }
func (fakePrograms) Build(string) string               { return "b" }

// fakeSets holds every engine set, each with the programs the Root names.
type fakeSets struct {
	dir   string
	files map[string]bool
}

func (s fakeSets) Acquire(_ context.Context, engine, build string, _ int64) (enginesets.Set, bool, error) {
	return enginesets.Set{Engine: engine, Build: build, Runtime: agentproto.RuntimeProgram, Dir: filepath.Join(s.dir, engine, build),
		Files: s.files}, false, nil
}
func (fakeSets) Hold(string, string) bool { return true }
func (fakeSets) Release(string, string)   {}

type fakeMem struct{}

func (fakeMem) MemInfo() (osx.MemInfo, error) {
	return osx.MemInfo{TotalMiB: 1 << 20, AvailableMiB: 1 << 20}, nil
}

type fakeSockets struct{}

func (fakeSockets) Listening(int) (bool, error)   { return false, nil }
func (fakeSockets) Established(int) (bool, error) { return false, nil }

type fakeProcs struct{}

func (fakeProcs) List() ([]osx.ProcInfo, error) { return nil, nil }
func (fakeProcs) Signal(int, osx.Sig) error     { return nil }
func (fakeProcs) Self() int                     { return 1 }

type fakeKLog struct{}

func (fakeKLog) OOMKilled(int) bool { return false }

// Root is the folder every fake node keeps its state, logs, programs,
// engine sets and models under (one per node, reused by every launch).
type Root struct {
	dir      string
	programs []string // the file names every engine set holds
	mu       sync.Mutex
	mk       map[string]bool
}

// NewRoot keeps the nodes' folders under dir; every engine set holds the
// program files named programs.
func NewRoot(dir string, programs ...string) *Root {
	return &Root{dir: dir, programs: programs, mk: map[string]bool{}}
}

func (r *Root) nodeDir(id string) string {
	return filepath.Join(r.dir, strings.ReplaceAll(id, ":", "_"))
}

// ModelFile makes the model file rel on node id (a host launch and a
// {file:} placeholder both need it readable).
func (r *Root) ModelFile(id, rel string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := filepath.Join(r.nodeDir(id), "models", filepath.FromSlash(rel))
	if r.mk[p] {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte("gguf"), 0o644); err != nil {
		return err
	}
	r.mk[p] = true
	return nil
}

// Launch runs req through a new launch manager of node n and returns what
// it would start, or the refusal ("reason: message"). The request's release
// and lease are set here.
func (r *Root) Launch(n Node, req agentproto.LaunchRequest) (Started, string) {
	dir := r.nodeDir(n.ID)
	run := &captureRunner{}
	cfg := launch.Config{StateDir: filepath.Join(dir, "run"), LogDir: filepath.Join(dir, "logs"),
		ProgramRoot: filepath.Join(dir, "programs"), BindAddr: n.Bind, ModelDir: filepath.Join(dir, "models"),
		CUDA: n.CUDA, LibraryPath: n.LibraryPath, WorkerPort: Port, HostPort: Port,
		EnginePortMin: Port, EnginePortMax: Port}
	files := map[string]bool{}
	for _, p := range r.programs {
		files[p] = true
	}
	dev := n.Device
	m := launch.New(cfg, launch.Deps{Clock: osx.NewFakeClock(1e9), Runner: run, Mem: fakeMem{}, Sockets: fakeSockets{},
		Procs: fakeProcs{}, KLog: fakeKLog{},
		PortFree:    func(string, int) error { return nil },
		Probe:       func(context.Context, string) error { return nil },
		HostHealthy: func(context.Context, string) bool { return false },
		Device:      func() (agentproto.Device, bool) { return dev, dev.Name != "" },
		Gate:        fakeGate{}, Programs: fakePrograms{dir: filepath.Join(dir, "programs", "release")},
		Engines:     fakeSets{dir: filepath.Join(dir, "engines"), files: files},
		HTTPHealthy: func(context.Context, string, string) bool { return false }})
	req.Release = Release
	req.LeaseTTLS = 20
	if _, ref := m.Start(context.Background(), req); ref != nil {
		return Started{}, ref.Error()
	}
	run.mu.Lock()
	s := run.last
	run.mu.Unlock()
	// the node's folder as <root>; on Windows its separators as /, so both
	// paths compare alike (filepath.ToSlash changes nothing elsewhere)
	fix := func(v string) string { return filepath.ToSlash(strings.ReplaceAll(v, dir, "<root>")) }
	out := Started{Program: filepath.Base(s.Path)}
	for _, a := range s.Args {
		out.Args = append(out.Args, fix(a))
	}
	for _, e := range s.Env {
		out.Env = append(out.Env, fix(e))
	}
	return out, ""
}
