package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/enginesets"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/modelpath"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

const genKey = "SeCrEt-key-0123456789abcdef"

const testImage = "registry.example/eng/server@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeSets is an EngineSets with fixed sets and use counts.
type fakeSets struct {
	mu       sync.Mutex
	sets     map[string]enginesets.Set
	err      error
	fetched  bool // what Acquire says
	inUse    map[string]int
	reserved []int64
}

func newFakeSets(dir string) *fakeSets {
	return &fakeSets{inUse: map[string]int{}, sets: map[string]enginesets.Set{
		"eng/b1": {Engine: "eng", Build: "b1", Runtime: agentproto.RuntimeProgram, Dir: dir,
			Files: map[string]bool{"bin/server": true}},
		"ctr/c1": {Engine: "ctr", Build: "c1", Runtime: agentproto.RuntimeContainer, Image: testImage},
	}}
}

func (f *fakeSets) Acquire(ctx context.Context, engine, build string, reserve int64) (enginesets.Set, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserved = append(f.reserved, reserve)
	if f.err != nil {
		return enginesets.Set{}, f.fetched, f.err
	}
	s, ok := f.sets[engine+"/"+build]
	if !ok {
		return enginesets.Set{}, true, fmt.Errorf("%w: GET manifest: HTTP 404", enginesets.ErrNotHeld)
	}
	f.inUse[engine+"/"+build]++
	return s, f.fetched, nil
}

func (f *fakeSets) Hold(engine, build string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sets[engine+"/"+build]; !ok {
		return false
	}
	f.inUse[engine+"/"+build]++
	return true
}

func (f *fakeSets) Release(engine, build string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inUse[engine+"/"+build]--
}

func (f *fakeSets) uses(k string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.inUse[k] }

// generic is a test manager with engine sets, a container runner and a
// log buffer.
type generic struct {
	*env
	sets *fakeSets
	ctr  *fakeRunner
	logs *syncBuffer
	// hostPath is Deps.HostPath of the managers newManager makes.
	hostPath func(ctx context.Context, p string) (string, error)
	// portBusy, when set, is asked before the env's portErr.
	portBusy func(addr string, port int) error
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newGeneric(t *testing.T, survives bool) *generic {
	e := newEnv(t, survives)
	g := &generic{env: e, sets: newFakeSets(filepath.Join(e.cfg.ProgramRoot, "engines", "eng", "b1", "files")),
		ctr: newFakeRunner(true), logs: &syncBuffer{}}
	e.cfg.EnginePortMin, e.cfg.EnginePortMax = 50100, 50109
	g.m = g.newManager(g.ctr)
	return g
}

func (g *generic) newManager(ctr runner.Runner) *Manager {
	e := g.env
	d := Deps{
		Clock: e.clock, Runner: e.runner, Mem: e.mem, Sockets: e.sockets, Procs: e.procs, KLog: e.klog,
		PortFree: func(addr string, port int) error {
			if g.portBusy != nil {
				if err := g.portBusy(addr, port); err != nil {
					return err
				}
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.portErr
		},
		Probe: func(ctx context.Context, addr string) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.probeOK[addr] {
				return nil
			}
			return errors.New("refused")
		},
		Device: func() (agentproto.Device, bool) {
			if e.device == nil {
				return agentproto.Device{}, false
			}
			return *e.device, true
		},
		Gate: e.gate, Programs: fakePrograms{dir: e.cfg.ProgramRoot},
		OnExit:  func(st agentproto.LaunchState) { e.exits <- st },
		OnError: func(s string) { e.mu.Lock(); e.errs = append(e.errs, s); e.mu.Unlock() },
		Logger:  slog.New(slog.NewTextHandler(g.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Engines: g.sets,
		HTTPHealthy: func(ctx context.Context, url, key string) bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.healthKeys = append(e.healthKeys, key)
			return e.healthy && strings.HasSuffix(url, "/health")
		},
	}
	if ctr != nil {
		d.Container = ctr
	}
	d.HostPath = g.hostPath
	d.OpenModel = e.openModel
	return New(e.cfg, d)
}

func engineReq(id string) agentproto.LaunchRequest {
	return agentproto.LaunchRequest{LaunchID: id, Role: agentproto.RoleEngine, Release: "0.1.0", Label: "img-model",
		LeaseTTLS: 20, MinMemAvailableMiB: 100, Generic: &agentproto.GenericSpec{
			Engine: "eng", Build: "b1", Runtime: agentproto.RuntimeProgram, Program: "bin/server",
			Args: []string{"--listen", "{bind}:{port}", "--key-file", "{keyfile}", "--model", "{file:m.gguf}",
				"--lib", "{engine_dir}/lib", "--auth={key}"},
			Env:        map[string]string{"SERVER_TOKEN": "{key}", "MODELS": "{models}"},
			HealthPath: "/health", ExpectRAMMiB: 2000, APIKey: genKey, Files: []string{"m.gguf"}}}
}

func (g *generic) writeModel(name string) {
	p := filepath.Join(g.cfg.ModelDir, filepath.FromSlash(name))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte("model"), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

// noKey fails when the key is in any reported or persisted text.
func (g *generic) noKey(what string, v any) {
	g.t.Helper()
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), genKey) {
		g.t.Fatalf("the key is in %s: %s", what, b)
	}
}

func (g *generic) noKeyAnywhere(id string) {
	g.t.Helper()
	g.noKey("the launch state", g.m.State())
	if strings.Contains(g.logs.String(), genKey) {
		g.t.Fatalf("the key is in the agent log:\n%s", g.logs.String())
	}
	if b, err := os.ReadFile(filepath.Join(g.m.stateDir(), id+".json")); err == nil && strings.Contains(string(b), genKey) {
		g.t.Fatalf("the key is in the launch record: %s", b)
	}
	if b, err := os.ReadFile(filepath.Join(g.cfg.LogDir, id+".log")); err == nil && strings.Contains(string(b), genKey) {
		g.t.Fatalf("the key is in the launch log: %s", b)
	}
}

func TestGenericProgramLifecycle(t *testing.T) {
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	g.run()
	st, ref := g.m.Start(context.Background(), engineReq("ln-g1"))
	if ref != nil {
		t.Fatalf("refused: %v", ref)
	}
	if st.State != agentproto.StateStarting || st.Role != agentproto.RoleEngine || st.Port != 50100 || st.Build != "b1" {
		t.Fatalf("%+v", st)
	}
	setDir := g.sets.sets["eng/b1"].Dir
	keyPath := filepath.Join(g.m.stateDir(), "ln-g1.key")
	modelPath, _ := modelpath.Join(g.cfg.ModelDir, "m.gguf")
	wantShown := []string{"bin/server", "--listen", "192.0.2.101:50100", "--key-file", keyPath, "--model", modelPath,
		"--lib", setDir + "/lib", "--auth={key}"}
	if strings.Join(st.Command, " ") != strings.Join(wantShown, " ") {
		t.Fatalf("command\n got %q\nwant %q", st.Command, wantShown)
	}
	sp := g.runner.lastSpec()
	if sp.Path != filepath.Join(setDir, "bin", "server") || sp.Unit != "potluck-launch-ln-g1" || sp.OOMScoreAdjust != LaunchOOMScoreAdjust {
		t.Fatalf("%+v", sp)
	}
	if sp.Args[len(sp.Args)-1] != "--auth="+genKey {
		t.Fatal("the process gets the key through {key}")
	}
	env := strings.Join(sp.Env, " ")
	if !strings.Contains(env, "SERVER_TOKEN="+genKey) || !strings.Contains(env, "MODELS="+g.cfg.ModelDir) {
		t.Fatal(env)
	}
	if b, err := os.ReadFile(keyPath); err != nil || strings.TrimSpace(string(b)) != genKey {
		t.Fatalf("key file: %q %v", b, err)
	}
	if fi, _ := os.Stat(keyPath); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v", fi.Mode())
	}
	if g.sets.uses("eng/b1") != 1 {
		t.Fatal("the set is in use while the launch runs")
	}
	if g.sets.reserved[0] != 2000 {
		t.Fatalf("reserve %v", g.sets.reserved)
	}
	g.noKeyAnywhere("ln-g1")
	// Ready once the health path answers.
	g.settle(5)
	if g.m.State().State != agentproto.StateStarting {
		t.Fatal("ready before health")
	}
	g.mu.Lock()
	g.healthy = true
	g.mu.Unlock()
	g.readyOn(50100)
	g.mu.Lock()
	keys := append([]string(nil), g.healthKeys...)
	g.mu.Unlock()
	if len(keys) == 0 || keys[len(keys)-1] != genKey {
		t.Fatalf("the health GET carries the launch's key: %q", keys)
	}
	if !g.m.Renew("ln-g1") {
		t.Fatal("lease")
	}
	// Stop: TERM, exit, the set is released and the key file removed.
	if _, err := g.m.Stop("ln-g1", false); err != nil {
		t.Fatal(err)
	}
	st = g.waitState(agentproto.StateExited)
	if st.Exit.Reason != agentproto.ExitStopped {
		t.Fatalf("%+v", st.Exit)
	}
	if g.sets.uses("eng/b1") != 0 {
		t.Fatal("the set is released at exit")
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatal("key file kept after exit")
	}
	g.noKeyAnywhere("ln-g1")
}

func TestGenericPortGiven(t *testing.T) {
	g := newGeneric(t, true)
	r := engineReq("ln-g2")
	r.Generic.Port, r.Generic.Files, r.Generic.Args = 51000, nil, []string{"--port", "{port}"}
	r.Generic.Env = nil
	st, ref := g.m.Start(context.Background(), r)
	if ref != nil || st.Port != 51000 || strings.Join(st.Command, " ") != "bin/server --port 51000" {
		t.Fatalf("%+v %v", st, ref)
	}
}

func TestGenericRefusals(t *testing.T) {
	type tc struct {
		name   string
		mod    func(*generic, *agentproto.LaunchRequest)
		reason string
		status int
	}
	cases := []tc{
		{"no generic object", func(g *generic, r *agentproto.LaunchRequest) { r.Generic = nil }, agentproto.ReasonInvalidRequest, 400},
		{"bad engine name", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Engine = "../x" }, agentproto.ReasonInvalidRequest, 400},
		{"unknown runtime", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Runtime = "wasm" }, agentproto.ReasonRuntimeUnsupported, 501},
		{"container without a container runner", func(g *generic, r *agentproto.LaunchRequest) {
			g.m = g.newManager(nil)
			r.Generic.Runtime, r.Generic.Program, r.Generic.Image = agentproto.RuntimeContainer, "", testImage
		}, agentproto.ReasonRuntimeUnsupported, 501},
		{"container engine not answering", func(g *generic, r *agentproto.LaunchRequest) {
			g.m.deps.ContainerUsable = func() bool { return false }
			r.Generic.Runtime, r.Generic.Program, r.Generic.Image = agentproto.RuntimeContainer, "", testImage
		}, agentproto.ReasonRuntimeUnsupported, 501},
		{"image by tag", func(g *generic, r *agentproto.LaunchRequest) {
			r.Generic.Runtime, r.Generic.Program, r.Generic.Image = agentproto.RuntimeContainer, "", "registry.example/eng/server:latest"
		}, agentproto.ReasonInvalidRequest, 400},
		{"program leaves the set", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Program = "../../bin/sh" }, agentproto.ReasonInvalidRequest, 400},
		{"program not in the set", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Program = "bin/other" }, agentproto.ReasonInvalidRequest, 400},
		{"bad api key", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.APIKey = "short" }, agentproto.ReasonInvalidRequest, 400},
		{"agent's own port", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Port = agentproto.PortAgent }, agentproto.ReasonInvalidRequest, 400},
		{"bad env name", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Env = map[string]string{"A-B": "x"} }, agentproto.ReasonInvalidRequest, 400},
		{"unknown placeholder", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Args = []string{"--x={nope}"} }, agentproto.ReasonBadPlaceholder, 400},
		{"addr placeholder left", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Args = []string{"{addr:worker}"} }, agentproto.ReasonBadPlaceholder, 400},
		{"unknown placeholder in env", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Env = map[string]string{"A": "{what}"} }, agentproto.ReasonBadPlaceholder, 400},
		{"key without api_key", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.APIKey = "" }, agentproto.ReasonBadPlaceholder, 400},
		{"file outside sources", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Files = []string{"../etc/passwd"} }, agentproto.ReasonFileOutsideSources, 400},
		{"file placeholder outside sources", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Args = []string{"{file:/etc/passwd}"} }, agentproto.ReasonFileOutsideSources, 400},
		{"dot folder", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Files = []string{".trash/m.gguf"} }, agentproto.ReasonFileOutsideSources, 400},
		{"push node", func(g *generic, r *agentproto.LaunchRequest) {
			g.cfg.PushOnly, g.cfg.ModelDir = true, ""
			g.m = g.newManager(g.ctr)
		}, agentproto.ReasonFileOutsideSources, 400},
		{"model missing", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Files = []string{"absent.gguf"} }, agentproto.ReasonModelNotFound, 404},
		{"share down", func(g *generic, r *agentproto.LaunchRequest) { g.gate.reachable = false }, agentproto.ReasonModelSourceUnreachable, 503},
		{"paused", func(g *generic, r *agentproto.LaunchRequest) { g.gate.paused = true }, agentproto.ReasonPaused, 409},
		{"release", func(g *generic, r *agentproto.LaunchRequest) { r.Release = "0.0.9" }, agentproto.ReasonReleaseMismatch, 409},
		{"would not fit RAM", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.ExpectRAMMiB = 11500 }, agentproto.ReasonWouldNotFit, 409},
		{"would not fit device", func(g *generic, r *agentproto.LaunchRequest) {
			g.device = &agentproto.Device{Name: "CUDA0", Backend: agentproto.BackendCUDA, TotalMiB: 8000, FreeMiB: 3000}
			r.Generic.ExpectMiB = 4000
		}, agentproto.ReasonWouldNotFit, 409},
		{"shared device counts against RAM", func(g *generic, r *agentproto.LaunchRequest) {
			g.device = &agentproto.Device{Name: "Vulkan0", Backend: agentproto.BackendVulkan, TotalMiB: 16000, FreeMiB: 15000, SharesSystemMemory: true}
			r.Generic.ExpectMiB, r.Generic.ExpectRAMMiB = 6000, 5500 // 12000 - 11500 < floor
		}, agentproto.ReasonWouldNotFit, 409},
		{"low memory", func(g *generic, r *agentproto.LaunchRequest) { r.MinMemAvailableMiB = 20000 }, agentproto.ReasonLowMemory, 507},
		{"no free port", func(g *generic, r *agentproto.LaunchRequest) { g.portErr = errors.New("in use") }, agentproto.ReasonPortInUse, 409},
		{"engine not held", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Build = "missing" }, agentproto.ReasonEngineNotHeld, 424},
		{"verification failed", func(g *generic, r *agentproto.LaunchRequest) {
			g.sets.err = fmt.Errorf("%w: srv: sha256 mismatch", enginesets.ErrNotHeld)
		}, agentproto.ReasonEngineNotHeld, 424},
		{"no files for the platform", func(g *generic, r *agentproto.LaunchRequest) {
			g.sets.err = fmt.Errorf("%w: eng/b1 has none for linux-arm64", enginesets.ErrNoPlatform)
		}, agentproto.ReasonRuntimeUnsupported, 501},
		{"runtime differs from the package", func(g *generic, r *agentproto.LaunchRequest) { r.Generic.Engine, r.Generic.Build = "ctr", "c1" }, agentproto.ReasonEngineNotHeld, 424},
		{"image differs from the package", func(g *generic, r *agentproto.LaunchRequest) {
			r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program = "ctr", "c1", agentproto.RuntimeContainer, ""
			r.Generic.Image = "registry.example/other@sha256:" + strings.Repeat("ee", 32)
			r.Generic.Args = []string{"{port}"}
		}, agentproto.ReasonEngineNotHeld, 424},
		{"engine_dir in a container", func(g *generic, r *agentproto.LaunchRequest) {
			r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program, r.Generic.Image = "ctr", "c1", agentproto.RuntimeContainer, "", testImage
			r.Generic.Args = []string{"{engine_dir}/x"}
		}, agentproto.ReasonBadPlaceholder, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGeneric(t, true)
			g.writeModel("m.gguf")
			r := engineReq("ln-r1")
			c.mod(g, &r)
			_, ref := g.m.Start(context.Background(), r)
			if ref == nil || ref.Body.Reason != c.reason || ref.Status != c.status {
				t.Fatalf("want %s %d, got %+v", c.reason, c.status, ref)
			}
			if strings.Contains(ref.Body.Message, genKey) {
				t.Fatal("the key is in the refusal")
			}
			for k, n := range g.sets.inUse {
				if n != 0 {
					t.Fatalf("set %s left in use (%d) after a refusal", k, n)
				}
			}
			if g.m.CurrentID() != nil || len(g.runner.specs)+len(g.ctr.specs) != 0 {
				t.Fatal("something started")
			}
			g.noKeyAnywhere("ln-r1")
		})
	}
	// Busy: a running launch refuses a generic one with its id.
	g := newGeneric(t, true)
	g.run()
	g.startReady("ln-w1")
	_, ref := g.m.Start(context.Background(), engineReq("ln-g9"))
	if ref == nil || ref.Body.Reason != agentproto.ReasonBusy || ref.Body.LaunchID != "ln-w1" {
		t.Fatalf("%+v", ref)
	}
}

func TestGenericStartFailureRedactsKey(t *testing.T) {
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	g.runner.startErr = errors.New("systemd-run --setenv=SERVER_TOKEN=" + genKey + " -- server: exit status 1")
	st, ref := g.m.Start(context.Background(), engineReq("ln-f1"))
	if ref != nil || st.State != agentproto.StateExited || st.Exit.Reason != agentproto.ExitStartFailed {
		t.Fatalf("%+v %v", st, ref)
	}
	if !strings.Contains(st.Exit.Message, "SERVER_TOKEN={key}") {
		t.Fatal(st.Exit.Message)
	}
	g.noKeyAnywhere("ln-f1")
	g.mu.Lock()
	errs := strings.Join(g.errs, "\n")
	g.mu.Unlock()
	if strings.Contains(errs, genKey) {
		t.Fatal("the key is in last_error")
	}
	if g.sets.uses("eng/b1") != 0 {
		t.Fatal("set held after a failed start")
	}
}

func TestGenericContainerLaunch(t *testing.T) {
	g := newGeneric(t, false) // a Docker agent: its own runner's children die with it
	g.writeModel("m.gguf")
	g.run()
	r := engineReq("ln-c1")
	r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program, r.Generic.Image = "ctr", "c1", agentproto.RuntimeContainer, "", testImage
	r.Generic.Args = []string{"--host", "{bind}", "--port", "{port}", "--model", "{file:m.gguf}", "--api-key-file", "{keyfile}"}
	r.Generic.Env = map[string]string{"HF_HOME": "{models}"}
	st, ref := g.m.Start(context.Background(), r)
	if ref != nil {
		t.Fatal(ref)
	}
	if len(g.runner.specs) != 0 || len(g.ctr.specs) != 1 {
		t.Fatal("a container launch goes to the container runner")
	}
	sp := g.ctr.lastSpec()
	if sp.Image != testImage || sp.Path != "" || len(sp.Ports) != 1 || sp.Ports[0] != st.Port || sp.BindAddr != "192.0.2.101" ||
		sp.MemoryLimitBytes != (2000+DefaultContainerMemMarginMiB)<<20 || !sp.GPU {
		t.Fatalf("%+v", sp)
	}
	// The model folder is bound (no HostPath: its own path); the key is not
	// bound but written into the container, at ContainerKeyPath.
	if len(sp.Mounts) != 1 || sp.Mounts[0] != (runner.Bind{Source: g.cfg.ModelDir, Target: g.cfg.ModelDir}) {
		t.Fatal(sp.Mounts)
	}
	if len(sp.Files) != 1 || sp.Files[0].Path != ContainerKeyPath || string(sp.Files[0].Data) != genKey || sp.Files[0].Mode != 0o444 {
		t.Fatalf("%+v", sp.Files)
	}
	if sp.Args[len(sp.Args)-1] != ContainerKeyPath {
		t.Fatal("{keyfile} in a container is the path inside it:", sp.Args)
	}
	if _, err := os.Stat(filepath.Join(g.m.stateDir(), "ln-c1.key")); err != nil {
		t.Fatal("the agent keeps its own key file (health check, re-adoption):", err)
	}
	if sp.Args[1] != "0.0.0.0" {
		t.Fatal("inside the container the process binds every address; the port is published on the node's")
	}
	if st.Command[0] != testImage {
		t.Fatal(st.Command)
	}
	g.noKeyAnywhere("ln-c1")
	// The agent restarts: the container outlives it and is adopted, even
	// though this agent's own runner does not survive.
	g.stop()
	m2 := g.newManager(g.ctr)
	if err := m2.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if id := m2.CurrentID(); id == nil || *id != "ln-c1" {
		t.Fatal("container launch not re-adopted")
	}
	if g.sets.uses("ctr/c1") != 2 {
		t.Fatalf("the re-adopted launch holds its set: %d", g.sets.uses("ctr/c1"))
	}
	// A forced stop kills it through the container runner.
	g.m = m2
	g.run()
	if _, err := m2.Stop("ln-c1", true); err != nil {
		t.Fatal(err)
	}
	p := g.ctr.proc("potluck-launch-ln-c1")
	agenttest.Eventually(t, 5*time.Second, "KILL", func() bool { s := p.signals(); return len(s) > 0 && s[0] == osx.SigKill })
	st = g.waitState(agentproto.StateExited)
	if st.Exit.Reason != agentproto.ExitForced {
		t.Fatalf("%+v", st.Exit)
	}
	// Reset lists the container runner's units too.
	g.ctr.Start(context.Background(), runner.Spec{Unit: "potluck-launch-stray"})
	ans := m2.Reset(context.Background())
	found := false
	for _, k := range ans.Killed {
		found = found || k.Unit == "potluck-launch-stray"
	}
	if !found {
		t.Fatalf("%+v", ans)
	}
}

func TestGenericOOMFromRunner(t *testing.T) {
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	g.run()
	if _, ref := g.m.Start(context.Background(), engineReq("ln-o1")); ref != nil {
		t.Fatal(ref)
	}
	g.mu.Lock()
	g.healthy = true
	g.mu.Unlock()
	g.readyOn(50100)
	g.runner.proc("potluck-launch-ln-o1").finish(runner.Exit{Known: true, Code: 137, Signal: "KILL", OOM: true})
	st := g.waitState(agentproto.StateExited)
	if st.Exit.Reason != agentproto.ExitOOMKill {
		t.Fatalf("%+v", st.Exit)
	}
}

// A launch that ends before it is ready, with nothing in its output that the
// agent knows: a kill for memory is named as one, whoever made it, and a
// program that exits with an error is start_failed.
func TestGenericEndsBeforeReady(t *testing.T) {
	for _, c := range []struct {
		name string
		exit runner.Exit
		klog bool // the kernel log names the process
		low  bool // free memory falls below the watchdog's floor
		want string
	}{
		{name: "the kernel log names the process", exit: runner.Exit{Known: true, Code: 137, Signal: "KILL"}, klog: true, want: agentproto.ExitOOMKill},
		{name: "the runner knows", exit: runner.Exit{Known: true, Code: 137, Signal: "KILL", OOM: true}, want: agentproto.ExitOOMKill},
		{name: "a child was killed, the program exits", exit: runner.Exit{Known: true, Code: 1, OOM: true}, want: agentproto.ExitOOMKill},
		{name: "the watchdog's kill", low: true, want: agentproto.ExitWatchdog},
		{name: "a failed start", exit: runner.Exit{Known: true, Code: 1}, want: agentproto.ExitStartFailed},
		{name: "killed, not for memory", exit: runner.Exit{Known: true, Code: 137, Signal: "KILL"}, want: agentproto.ExitStartFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGeneric(t, true)
			g.writeModel("m.gguf")
			g.run()
			if _, ref := g.m.Start(context.Background(), engineReq("ln-b1")); ref != nil {
				t.Fatal(ref)
			}
			g.appendLog("ln-b1", "reading weights\n")
			p := g.runner.proc("potluck-launch-ln-b1")
			if c.low {
				g.mem.set(999) // the floor is 1000; the watchdog's SIGKILL ends the process
			} else {
				if c.klog {
					g.klog.oom[p.pid] = true
				}
				p.finish(c.exit)
			}
			st := g.waitState(agentproto.StateExited)
			if st.Exit.Reason != c.want {
				t.Fatalf("got %s %q, want %s", st.Exit.Reason, st.Exit.Message, c.want)
			}
		})
	}
}

// The worker and host launches build exactly the command lines they built
// before generic launches existed, with or without the generic deps.
func TestWorkerAndHostCommandsUnchanged(t *testing.T) {
	plain := newEnv(t, true)
	g := newGeneric(t, true)
	for _, e := range []*env{plain, g.env} {
		os.WriteFile(filepath.Join(e.cfg.ModelDir, "m.gguf"), []byte("x"), 0o644)
		e.device = &agentproto.Device{Name: "Vulkan0", Backend: agentproto.BackendVulkan, FreeMiB: 9000, TotalMiB: 16000}
		e.setProbe("192.0.2.50:50052", true)
	}
	if g.m.deps.Engines == nil || g.m.deps.Container == nil {
		t.Fatal("the generic env has the generic deps")
	}
	host := agentproto.LaunchRequest{LaunchID: "ln-h", Role: agentproto.RoleHost, Release: "0.1.0", LeaseTTLS: 20,
		Host: &agentproto.HostSpec{Model: "m.gguf", Ctx: 4096, Parallel: 2, Workers: []string{"192.0.2.50:50052"},
			TensorSplit: []float64{1, 1}, APIKey: "abcdefghijklmnop1234", ExpectMiB: 1000, ExtraArgs: []string{"-fa", "on"}}}
	var specs [2][]runner.Spec
	for i, m := range []*Manager{plain.m, g.m} {
		w := workerReq("ln-w")
		w.Worker.ExtraArgs = []string{"--threads", "4"}
		w.Worker.ExpectMiB = 500
		if _, ref := m.Start(context.Background(), w); ref != nil {
			t.Fatal(ref)
		}
		m.Stop("ln-w", true)
		agenttest.Eventually(t, 5*time.Second, "worker gone", func() bool {
			r := []*fakeRunner{plain.runner, g.runner}[i]
			return !r.proc("potluck-launch-ln-w").alive()
		})
	}
	specs[0] = append(specs[0], plain.runner.lastSpec())
	specs[1] = append(specs[1], g.runner.lastSpec())
	for _, e := range []*env{plain, g.env} {
		e.run()
	}
	for _, e := range []*env{plain, g.env} {
		e.waitState(agentproto.StateExited)
	}
	for i, m := range []*Manager{plain.m, g.m} {
		if _, ref := m.Start(context.Background(), host); ref != nil {
			t.Fatal(i, ref)
		}
	}
	specs[0] = append(specs[0], plain.runner.lastSpec())
	specs[1] = append(specs[1], g.runner.lastSpec())
	for i := range specs[0] {
		a, b := specs[0][i], specs[1][i]
		// The two managers differ by their test folder only.
		norm := func(x string) string {
			for _, e := range []*env{plain, g.env} {
				q, _ := json.Marshal(filepath.Dir(e.cfg.StateDir))
				x = strings.ReplaceAll(x, strings.Trim(string(q), `"`), "<root>")
			}
			return x
		}
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if norm(string(ja)) != norm(string(jb)) {
			t.Fatalf("spec %d differs:\n%s\n%s", i, norm(string(ja)), norm(string(jb)))
		}
		if a.Image != "" || a.MemoryLimitBytes != 0 || len(a.Ports) != 0 {
			t.Fatalf("container fields on a llama launch: %+v", a)
		}
	}
	want := "--host 192.0.2.101 --port 50052 --model-dir <models> --threads 4"
	if got := strings.ReplaceAll(strings.Join(specs[0][0].Args, " "), plain.cfg.ModelDir, "<models>"); got != want {
		t.Fatalf("worker args %q", got)
	}
	wantHost := "--host 192.0.2.101 --port 50061 -m <models>/m.gguf -c 8192 --parallel 2 --rpc 192.0.2.50:50052 --device Vulkan0,RPC0 --tensor-split 1,1 --api-key-file <state>/launch/ln-h.key -fa on"
	got := strings.Join(specs[0][1].Args, " ")
	got = strings.ReplaceAll(got, strings.TrimRight(plain.cfg.ModelDir, `/\`), "<models>")
	got = strings.ReplaceAll(got, filepath.Join(plain.cfg.StateDir, "launch"), "<state>/launch")
	got = strings.ReplaceAll(got, `\`, "/")
	if got != wantHost {
		t.Fatalf("host args\n got %q\nwant %q", got, wantHost)
	}
}

// buildServer builds a tiny HTTP server program: it serves /health on the
// address of its --listen flag, reports how many bytes its --key-file has
// (never the key) and exits 0 on SIGTERM.
func buildServer(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain")
	}
	src := filepath.Join(t.TempDir(), "server.go")
	os.WriteFile(src, []byte(`package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	listen := flag.String("listen", "", "")
	keyFile := flag.String("key-file", "", "")
	flag.String("model", "", "")
	flag.String("lib", "", "")
	flag.String("auth", "", "")
	flag.Parse()
	b, err := os.ReadFile(*keyFile)
	fmt.Printf("server: key file holds %d bytes (err %v), token set %v\n", len(b), err, os.Getenv("SERVER_TOKEN") != "")
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	go func() {
		if err := http.ListenAndServe(*listen, nil); err != nil {
			fmt.Println("server:", err)
			os.Exit(3)
		}
	}()
	fmt.Println("server: listening on", *listen)
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, os.Interrupt)
	<-c
	fmt.Println("server: stopping")
}
`), 0o644)
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "bin", "server"), src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
	cmd.Dir = filepath.Dir(src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
}

func TestGenericLifecycleOnChildRunner(t *testing.T) {
	e := newEnv(t, false)
	e.cfg.BindAddr = "127.0.0.1"
	e.cfg.EnginePortMin, e.cfg.EnginePortMax = 0, 0 // the defaults
	setDir := filepath.Join(e.cfg.ProgramRoot, "engines", "eng", "b1", "files")
	buildServer(t, setDir)
	os.WriteFile(filepath.Join(e.cfg.ModelDir, "m.gguf"), []byte("model"), 0o644)
	sets := newFakeSets(setDir)
	logs := &syncBuffer{}
	var sockets osx.Sockets // the real table where there is one: the program really listens
	if runtime.GOOS == "linux" {
		sockets = osx.ProcNetSockets{}
	}
	m := New(e.cfg, Deps{Clock: e.clock, Runner: runner.NewChild(), Mem: e.mem, Sockets: sockets, Procs: e.procs, KLog: e.klog,
		Gate: e.gate, Programs: fakePrograms{dir: e.cfg.ProgramRoot}, Engines: sets,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		OnExit: func(st agentproto.LaunchState) { e.exits <- st }})
	e.m = m
	e.run()
	r := engineReq("ln-child")
	st, ref := m.Start(context.Background(), r)
	if ref != nil {
		t.Fatal(ref)
	}
	if st.Port < DefaultEnginePortMin || st.Port > DefaultEnginePortMax {
		t.Fatalf("port %d", st.Port)
	}
	agenttest.Eventually(t, 20*time.Second, "ready", func() bool {
		s := m.State()
		if s.State == agentproto.StateExited {
			data, _, _, _ := m.Log(0, 1<<20)
			t.Fatalf("exited: %+v\n%s", s.Exit, data)
		}
		return s.State == agentproto.StateReady
	})
	if !HTTPHealthy(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/health", st.Port), "") {
		t.Fatal("the program serves the reported port")
	}
	agenttest.Eventually(t, 5*time.Second, "log line", func() bool {
		data, _, _, _ := m.Log(0, 1<<20)
		return strings.Contains(string(data), fmt.Sprintf("key file holds %d bytes", len(genKey)+1)) &&
			strings.Contains(string(data), "token set true")
	})
	if _, err := m.Stop("ln-child", false); err != nil {
		t.Fatal(err)
	}
	st = e.waitState(agentproto.StateExited)
	if st.Exit.Reason != agentproto.ExitStopped || len(st.Exit.LogTail) == 0 {
		t.Fatalf("%+v", st.Exit)
	}
	data, _, _, _ := m.Log(0, 1<<20)
	b, _ := json.Marshal(st)
	if strings.Contains(string(data), genKey) || strings.Contains(string(b), genKey) || strings.Contains(logs.String(), genKey) {
		t.Fatal("the key leaked")
	}
	if sets.uses("eng/b1") != 0 {
		t.Fatal("set still in use")
	}
}

// --container-publish-ip: the container's port is published on that
// address; the process inside still binds 0.0.0.0, and the default is the
// node's own address (TestGenericContainerLaunch).
func TestGenericContainerPublishIP(t *testing.T) {
	g := newGeneric(t, false)
	g.env.cfg.ContainerPublishIP = "0.0.0.0"
	g.m = g.newManager(g.ctr)
	g.run()
	r := engineReq("ln-p1")
	r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program, r.Generic.Image = "ctr", "c1", agentproto.RuntimeContainer, "", testImage
	r.Generic.Args = []string{"--host", "{bind}", "--port", "{port}"}
	r.Generic.Files = nil
	if _, ref := g.m.Start(context.Background(), r); ref != nil {
		t.Fatal(ref)
	}
	if sp := g.ctr.lastSpec(); sp.BindAddr != "0.0.0.0" || sp.Args[1] != "0.0.0.0" {
		t.Fatalf("%+v", sp)
	}
}

// shm_mib sizes /dev/shm of a container; a program takes none, a negative
// size is refused.
func TestGenericShmMiB(t *testing.T) {
	for _, c := range []struct {
		rt   string
		shm  int64
		want bool
	}{{agentproto.RuntimeContainer, 1024, true}, {agentproto.RuntimeContainer, 0, true}, {agentproto.RuntimeProgram, 64, false}, {agentproto.RuntimeContainer, -1, false}} {
		g := newGeneric(t, false)
		g.run()
		r := engineReq("ln-s1")
		r.Generic.ShmMiB = c.shm
		if c.rt == agentproto.RuntimeContainer {
			r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program, r.Generic.Image = "ctr", "c1", c.rt, "", testImage
			r.Generic.Args, r.Generic.Files = []string{"--port", "{port}"}, nil
		}
		_, ref := g.m.Start(context.Background(), r)
		if c.want {
			if ref != nil {
				t.Fatalf("%s %d: %+v", c.rt, c.shm, ref)
			}
			if sp := g.ctr.lastSpec(); sp.ShmBytes != c.shm<<20 {
				t.Fatalf("%+v", sp)
			}
		} else if ref == nil || ref.Body.Reason != agentproto.ReasonInvalidRequest {
			t.Fatalf("%s %d: %+v", c.rt, c.shm, ref)
		}
	}
}

// A containerised agent: the model folder is bound from its host-side path;
// a launch that needs models is refused when there is none; {key} in a
// container's args is refused (it would be in docker inspect).
func TestGenericContainerHostPaths(t *testing.T) {
	ctrReq := func(id string) agentproto.LaunchRequest {
		r := engineReq(id)
		r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program, r.Generic.Image = "ctr", "c1", agentproto.RuntimeContainer, "", testImage
		r.Generic.Args = []string{"--model", "{file:m.gguf}", "--api-key-file", "{keyfile}"}
		r.Generic.Env = map[string]string{"TOKEN": "{key}"}
		return r
	}
	g := newGeneric(t, false)
	g.hostPath = func(_ context.Context, p string) (string, error) { return "/srv/host-models", nil }
	g.m = g.newManager(g.ctr)
	g.writeModel("m.gguf")
	g.run()
	if _, ref := g.m.Start(context.Background(), ctrReq("ln-h1")); ref != nil {
		t.Fatal(ref)
	}
	sp := g.ctr.lastSpec()
	if len(sp.Mounts) != 1 || sp.Mounts[0] != (runner.Bind{Source: "/srv/host-models", Target: g.cfg.ModelDir}) {
		t.Fatal(sp.Mounts)
	}
	g.stop()

	// No host-side source: refused before anything starts, set released.
	g = newGeneric(t, false)
	g.hostPath = func(_ context.Context, p string) (string, error) {
		return "", errors.New(p + " is inside the agent's container on no bind mount or volume")
	}
	g.m = g.newManager(g.ctr)
	g.writeModel("m.gguf")
	g.run()
	_, ref := g.m.Start(context.Background(), ctrReq("ln-h2"))
	if ref == nil || ref.Body.Reason != agentproto.ReasonRuntimeUnsupported || !strings.Contains(ref.Body.Message, "no bind mount or volume") {
		t.Fatalf("%+v", ref)
	}
	if len(g.ctr.specs) != 0 || g.sets.uses("ctr/c1") != 0 || g.m.CurrentID() != nil {
		t.Fatal("started or held")
	}
	// A launch that names no model starts without the folder.
	r := ctrReq("ln-h3")
	r.Generic.Args, r.Generic.Files = []string{"--api-key-file", "{keyfile}"}, nil
	if _, ref := g.m.Start(context.Background(), r); ref != nil {
		t.Fatal(ref)
	}
	if sp := g.ctr.lastSpec(); len(sp.Mounts) != 0 || len(sp.Files) != 1 {
		t.Fatalf("%+v %+v", sp.Mounts, sp.Files)
	}
	g.stop()

	// {key} in args is refused for a container, still fine in env.
	g = newGeneric(t, false)
	g.writeModel("m.gguf")
	g.run()
	r = ctrReq("ln-h4")
	r.Generic.Args = append(r.Generic.Args, "--api-key", "{key}")
	_, ref = g.m.Start(context.Background(), r)
	if ref == nil || ref.Body.Reason != agentproto.ReasonBadPlaceholder || !strings.Contains(ref.Body.Message, "docker inspect") || !strings.Contains(ref.Body.Message, "/potluck-launch/key") || !strings.Contains(ref.Body.Message, "Config.Env") {
		t.Fatalf("%+v", ref)
	}
	if len(g.ctr.specs) != 0 {
		t.Fatal("started")
	}
	g.noKeyAnywhere("ln-h4")
}

// A port of the engine range that other software holds on any address
// (0.0.0.0, or the container publish address) is skipped, not only one bound
// on the node's address.
func TestGenericSkipsPortsBoundElsewhere(t *testing.T) {
	g := newGeneric(t, true)
	var asked []string
	g.portBusy = func(addr string, port int) error {
		asked = append(asked, fmt.Sprintf("%s:%d", addr, port))
		if port == 50100 && addr == "0.0.0.0" {
			return errors.New("address already in use")
		}
		return nil
	}
	g.m = g.newManager(g.ctr)
	g.writeModel("m.gguf")
	g.run()
	st, ref := g.m.Start(context.Background(), engineReq("ln-p1"))
	if ref != nil || st.Port != 50101 {
		t.Fatalf("%+v %v (asked %v)", st, ref, asked)
	}
	if asked[0] != "192.0.2.101:50100" || asked[1] != "0.0.0.0:50100" {
		t.Fatal(asked)
	}
	g.stop()
	// A port the request names: refused port_in_use when taken on 0.0.0.0.
	g = newGeneric(t, true)
	g.portBusy = func(addr string, port int) error {
		if addr == "0.0.0.0" {
			return errors.New("address already in use")
		}
		return nil
	}
	g.m = g.newManager(g.ctr)
	g.writeModel("m.gguf")
	g.run()
	r := engineReq("ln-p2")
	r.Generic.Port = 50150
	if _, ref := g.m.Start(context.Background(), r); ref == nil || ref.Body.Reason != agentproto.ReasonPortInUse {
		t.Fatalf("%+v", ref)
	}
}

// The agent's log names a launch, not its command line: neither when it runs
// nor when the start fails with an error that quotes it. The launch's state
// has both.
func TestGenericLogHasNoCommand(t *testing.T) {
	const arg = "planted-argument-7f3a"
	for _, fails := range []bool{false, true} {
		g := newGeneric(t, true)
		g.writeModel("m.gguf")
		if fails {
			g.runner.startErr = errors.New("run-unit -- server --tag " + arg + ": exit status 1")
		}
		g.run()
		req := engineReq("ln-p1")
		req.Generic.Args = append(req.Generic.Args, "--tag", arg)
		st, ref := g.m.Start(context.Background(), req)
		if ref != nil {
			t.Fatalf("refused: %v", ref)
		}
		if b, _ := json.Marshal(st); !strings.Contains(string(b), arg) {
			t.Errorf("the state lost the command: %s", b)
		}
		want := "launch started"
		if fails {
			want = "launch start failed"
		}
		if out := g.logs.String(); !strings.Contains(out, want) || strings.Contains(out, arg) {
			t.Errorf("fails=%v: want %q and no command in:\n%s", fails, want, out)
		}
	}
}
