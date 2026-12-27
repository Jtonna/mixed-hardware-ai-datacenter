package llama_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/enginesets"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/launch"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// The real agent launch manager (internal/agent/launch) with fakes for the
// machine: it gets a launch request and hands the runner a process spec,
// which is what this test compares. Nothing is started.

const (
	agentRelease = "0.0.0-diff"
	// enginePort is every launch's port: the host port, the worker port and
	// the one-port engine range, so both paths name the same port.
	enginePort = 50150
)

// agentNode is one fake node.
type agentNode struct {
	id, bind   string
	device     agentproto.Device
	cuda       bool
	libraryDir string
}

// started is what the manager handed the runner, with the node's folders
// written as <root>.
type started struct {
	Program string // the program file's name
	Args    []string
	Env     []string
}

type captureRunner struct {
	mu   sync.Mutex
	last runner.Spec
}

type idleProc struct{ unit string }

func (p idleProc) Unit() string                                                     { return p.unit }
func (idleProc) PID() int                                                           { return 4242 }
func (idleProc) Signal(osx.Sig) error                                               { return nil }
func (idleProc) Done() <-chan struct{}                                              { return nil }
func (idleProc) Exit() runner.Exit                                                  { return runner.Exit{} }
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
func (fakeGate) Release() string            { return agentRelease }
func (fakeGate) ProgramsReady() bool        { return true }
func (fakeGate) ModelSourceReachable() bool { return true }
func (fakeGate) WaitDevicesRead()           {}

type fakePrograms struct{ dir string }

func (p fakePrograms) Path(name string) (string, bool) { return filepath.Join(p.dir, name), true }
func (fakePrograms) Build(string) string               { return "b" }

type fakeSets struct{ dir string }

func (s fakeSets) Acquire(_ context.Context, engine, build string, _ int64) (enginesets.Set, error) {
	return enginesets.Set{Engine: engine, Build: build, Runtime: agentproto.RuntimeProgram, Dir: s.dir,
		Files: map[string]bool{"llama-server": true, "rpc-server": true}}, nil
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

// agentRoot is the folder every fake node keeps its state, logs, programs,
// engine sets and models under (one per node, reused by every launch).
type agentRoot struct {
	dir string
	mu  sync.Mutex
	mk  map[string]bool
}

func newAgentRoot(t *testing.T) *agentRoot {
	return &agentRoot{dir: t.TempDir(), mk: map[string]bool{}}
}

func (r *agentRoot) nodeDir(id string) string {
	return filepath.Join(r.dir, strings.ReplaceAll(id, ":", "_"))
}

// modelFile makes the model file rel on node id (a host launch and a
// {file:} placeholder both need it readable).
func (r *agentRoot) modelFile(t *testing.T, id, rel string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	p := filepath.Join(r.nodeDir(id), "models", filepath.FromSlash(rel))
	if r.mk[p] {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.mk[p] = true
}

// launchOn runs req through a new launch manager of node n and returns
// what it would start, or the refusal ("reason: message").
func (r *agentRoot) launchOn(t *testing.T, n agentNode, req agentproto.LaunchRequest) (started, string) {
	t.Helper()
	dir := r.nodeDir(n.id)
	run := &captureRunner{}
	cfg := launch.Config{StateDir: filepath.Join(dir, "run"), LogDir: filepath.Join(dir, "logs"),
		ProgramRoot: filepath.Join(dir, "programs"), BindAddr: n.bind, ModelDir: filepath.Join(dir, "models"),
		CUDA: n.cuda, LibraryPath: n.libraryDir, WorkerPort: enginePort, HostPort: enginePort,
		EnginePortMin: enginePort, EnginePortMax: enginePort}
	dev := n.device
	m := launch.New(cfg, launch.Deps{Clock: osx.NewFakeClock(1e9), Runner: run, Mem: fakeMem{}, Sockets: fakeSockets{},
		Procs: fakeProcs{}, KLog: fakeKLog{},
		PortFree:    func(string, int) error { return nil },
		Probe:       func(context.Context, string) error { return nil },
		HostHealthy: func(context.Context, string) bool { return false },
		Device:      func() (agentproto.Device, bool) { return dev, dev.Name != "" },
		Gate:        fakeGate{}, Programs: fakePrograms{dir: filepath.Join(dir, "programs", "release")},
		Engines:     fakeSets{dir: filepath.Join(dir, "engines", "llama")},
		HTTPHealthy: func(context.Context, string, string) bool { return false }})
	req.Release = agentRelease
	req.LeaseTTLS = 20
	if _, ref := m.Start(context.Background(), req); ref != nil {
		return started{}, ref.Error()
	}
	run.mu.Lock()
	s := run.last
	run.mu.Unlock()
	fix := func(v string) string { return strings.ReplaceAll(strings.ReplaceAll(v, dir, "<root>"), `\`, "/") }
	out := started{Program: filepath.Base(s.Path)}
	for _, a := range s.Args {
		out.Args = append(out.Args, fix(a))
	}
	for _, e := range s.Env {
		out.Env = append(out.Env, fix(e))
	}
	return out, ""
}
