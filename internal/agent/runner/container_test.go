package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
)

// fakeEngine is an in-memory container engine.
type fakeEngine struct {
	mu      sync.Mutex
	next    int
	cs      map[string]*fakeCtr // by id
	created []ContainerSpec
	kills   []string
	removed []string
	pingErr error
	nvidia  bool
}

type fakeCtr struct {
	st   ContainerState
	spec ContainerSpec
	logs strings.Builder
	done chan struct{}
}

func newFakeEngine() *fakeEngine { return &fakeEngine{cs: map[string]*fakeCtr{}} }

func (e *fakeEngine) Ping(context.Context) error { return e.pingErr }
func (e *fakeEngine) HasNvidiaRuntime(context.Context) (bool, error) {
	return e.nvidia, nil
}

func (e *fakeEngine) Create(_ context.Context, s ContainerSpec) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.cs {
		if c.st.Name == s.Name {
			return "", fmt.Errorf("docker POST /containers/create: HTTP 409: name %s in use", s.Name)
		}
	}
	e.next++
	id := fmt.Sprintf("c%04d", e.next)
	e.cs[id] = &fakeCtr{st: ContainerState{ID: id, Name: s.Name, Labels: s.Labels, ExitCode: 0}, spec: s, done: make(chan struct{})}
	e.created = append(e.created, s)
	return id, nil
}

func (e *fakeEngine) get(idOrName string) *fakeCtr {
	if c, ok := e.cs[idOrName]; ok {
		return c
	}
	for _, c := range e.cs {
		if c.st.Name == idOrName {
			return c
		}
	}
	return nil
}

func (e *fakeEngine) Start(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.get(id)
	if c == nil {
		return ErrNoContainer
	}
	c.st.Running, c.st.Pid = true, 4242
	fmt.Fprintf(&c.logs, "started %s\n", strings.Join(c.spec.Cmd, " "))
	return nil
}

// exit ends a container as its process would.
func (e *fakeEngine) exit(idOrName string, code int, oom bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.get(idOrName)
	if c == nil || !c.st.Running {
		return
	}
	c.st.Running, c.st.ExitCode, c.st.OOMKilled = false, code, oom
	close(c.done)
}

func (e *fakeEngine) Kill(_ context.Context, id, sig string) error {
	e.mu.Lock()
	e.kills = append(e.kills, id+":"+sig)
	e.mu.Unlock()
	code := 143
	if sig == "KILL" {
		code = 137
	}
	e.exit(id, code, false)
	return nil
}

func (e *fakeEngine) Inspect(_ context.Context, idOrName string) (ContainerState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.get(idOrName)
	if c == nil {
		return ContainerState{}, ErrNoContainer
	}
	return c.st, nil
}

func (e *fakeEngine) Wait(ctx context.Context, id string) (int, error) {
	e.mu.Lock()
	c := e.get(id)
	e.mu.Unlock()
	if c == nil {
		return -1, ErrNoContainer
	}
	select {
	case <-c.done:
	case <-ctx.Done():
		return -1, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return c.st.ExitCode, nil
}

func (e *fakeEngine) Remove(_ context.Context, id string) error {
	e.mu.Lock()
	c := e.get(id)
	e.mu.Unlock()
	if c == nil {
		return ErrNoContainer
	}
	e.exit(id, 137, false)
	e.mu.Lock()
	delete(e.cs, c.st.ID)
	e.removed = append(e.removed, c.st.ID)
	e.mu.Unlock()
	return nil
}

func (e *fakeEngine) List(_ context.Context, label string) ([]ContainerState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []ContainerState
	for _, c := range e.cs {
		if _, ok := c.st.Labels[label]; ok {
			out = append(out, c.st)
		}
	}
	return out, nil
}

func (e *fakeEngine) Logs(ctx context.Context, id string, since time.Time, w io.Writer) error {
	e.mu.Lock()
	c := e.get(id)
	e.mu.Unlock()
	if c == nil {
		return ErrNoContainer
	}
	select {
	case <-c.done:
	case <-ctx.Done():
	}
	e.mu.Lock()
	text := c.logs.String()
	e.mu.Unlock()
	if !since.IsZero() {
		text = "after restart\n"
	}
	_, err := io.WriteString(w, text)
	return err
}

// addForeign adds a container another program owns, named like ours.
func (e *fakeEngine) addForeign(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.next++
	id := fmt.Sprintf("c%04d", e.next)
	e.cs[id] = &fakeCtr{st: ContainerState{ID: id, Name: name, Running: true}, done: make(chan struct{})}
}

const digestImg = "registry.example/eng/img@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func cspec(dir, unit string) Spec {
	return Spec{Unit: unit, Image: digestImg, Args: []string{"--port", "50100"}, Env: []string{"A=1"},
		LogPath: filepath.Join(dir, "l.log"), ExitPath: filepath.Join(dir, "l.exit"),
		Mounts: []Bind{{Source: "/srv/models", Target: "/models"}}, Ports: []int{50100}, BindAddr: "192.0.2.5", MemoryLimitBytes: 2 << 30, GPU: true, OOMScoreAdjust: 900}
}

func waitDone(t *testing.T, p Proc) Exit {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not done")
	}
	return p.Exit()
}

func TestContainerStartRefusesTagsAndNoLimit(t *testing.T) {
	c := NewContainer(newFakeEngine(), true, nil)
	s := cspec(t.TempDir(), "potluck-launch-ln-1")
	s.Image = "registry.example/eng/img:latest"
	if _, err := c.Start(context.Background(), s); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatal(err)
	}
	s = cspec(t.TempDir(), "potluck-launch-ln-1")
	s.MemoryLimitBytes = 0
	if _, err := c.Start(context.Background(), s); err == nil || !strings.Contains(err.Error(), "memory limit") {
		t.Fatal(err)
	}
}

func TestContainerLifecycle(t *testing.T) {
	e := newFakeEngine()
	c := NewContainer(e, true, nil)
	dir := t.TempDir()
	p, err := c.Start(context.Background(), cspec(dir, "potluck-launch-ln-1"))
	if err != nil {
		t.Fatal(err)
	}
	got := e.created[0]
	if got.Name != "potluck-ln-1" || got.Image != digestImg || got.MemoryBytes != 2<<30 || !got.GPU ||
		got.Labels[LabelUnit] != "potluck-launch-ln-1" || got.BindAddr != "192.0.2.5" || got.Ports[0] != 50100 ||
		got.Binds[0] != (Bind{Source: "/srv/models", Target: "/models"}) || got.OOMScoreAdj != 900 {
		t.Fatalf("%+v", got)
	}
	if p.PID() != 4242 {
		t.Fatal(p.PID())
	}
	if _, err := c.Start(context.Background(), cspec(dir, "potluck-launch-ln-1")); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	units, _ := c.List(context.Background(), "potluck-launch-")
	if strings.Join(units, ",") != "potluck-launch-ln-1" {
		t.Fatal(units)
	}
	if err := p.Signal(osx.SigTerm); err != nil {
		t.Fatal(err)
	}
	ex := waitDone(t, p)
	if !ex.Known || ex.Code != 143 || ex.Signal != "TERM" {
		t.Fatalf("%+v", ex)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "l.log")); !strings.Contains(string(b), "started --port 50100") {
		t.Fatalf("logs not relayed: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "l.exit")); strings.TrimSpace(string(b)) != "killed TERM" {
		t.Fatalf("exit file %q", b)
	}
	if len(e.removed) != 1 {
		t.Fatal("removed after the exit")
	}
	if units, _ := c.List(context.Background(), "potluck-launch-"); len(units) != 0 {
		t.Fatal(units)
	}
}

func TestContainerNoGPUWithoutNvidiaRuntime(t *testing.T) {
	e := newFakeEngine()
	c := NewContainer(e, false, nil)
	p, err := c.Start(context.Background(), cspec(t.TempDir(), "potluck-launch-ln-2"))
	if err != nil {
		t.Fatal(err)
	}
	if e.created[0].GPU {
		t.Fatal("GPU asked without the Nvidia runtime")
	}
	c.Stop(context.Background(), "potluck-launch-ln-2")
	waitDone(t, p)
}

func TestContainerOOMAndStop(t *testing.T) {
	e := newFakeEngine()
	c := NewContainer(e, true, nil)
	p, err := c.Start(context.Background(), cspec(t.TempDir(), "potluck-launch-ln-3"))
	if err != nil {
		t.Fatal(err)
	}
	e.exit("potluck-ln-3", 137, true)
	if ex := waitDone(t, p); !ex.OOM || ex.Signal != "KILL" {
		t.Fatalf("%+v", ex)
	}
	// Stop kills and removes.
	p, err = c.Start(context.Background(), cspec(t.TempDir(), "potluck-launch-ln-4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(context.Background(), "potluck-launch-ln-4"); err != nil {
		t.Fatal(err)
	}
	waitDone(t, p)
	if _, err := e.Inspect(context.Background(), "potluck-ln-4"); !errors.Is(err, ErrNoContainer) {
		t.Fatal("not removed")
	}
}

func TestContainerAdoptAfterRestartAndForeignContainers(t *testing.T) {
	e := newFakeEngine()
	dir := t.TempDir()
	// The container of the agent process that went away: created on the
	// engine directly. A first runner kept alive here would keep watching
	// the same container beside the second one (a race of the test, not a
	// state a real restart has).
	prev := cspec(dir, "potluck-launch-ln-5")
	id, err := e.Create(context.Background(), ContainerSpec{Name: ContainerName(prev.Unit), Image: prev.Image,
		Cmd: prev.Args, Labels: map[string]string{LabelUnit: prev.Unit}, MemoryBytes: prev.MemoryLimitBytes})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	e.addForeign("potluck-agent") // the agent's own container: never ours
	e.addForeign("potluck-ln-6")  // named like ours, no label
	// A new agent process: a new runner on the same engine.
	c2 := NewContainer(e, true, nil)
	units, _ := c2.List(context.Background(), "potluck-launch-")
	if strings.Join(units, ",") != "potluck-launch-ln-5" {
		t.Fatal(units)
	}
	if p, err := c2.Adopt(context.Background(), "potluck-launch-ln-6", ""); p != nil || err != nil {
		t.Fatal("a container without our label is not adopted")
	}
	c2.SetAdoptLog("potluck-launch-ln-5", filepath.Join(dir, "l.log"))
	p, err := c2.Adopt(context.Background(), "potluck-launch-ln-5", filepath.Join(dir, "l.exit"))
	if err != nil || p == nil {
		t.Fatal(p, err)
	}
	if err := c2.Stop(context.Background(), "potluck-launch-ln-6"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Inspect(context.Background(), "potluck-ln-6"); err != nil {
		t.Fatal("Stop removed a container that is not ours")
	}
	p.Signal(osx.SigKill)
	if ex := waitDone(t, p); ex.Code != 137 {
		t.Fatalf("%+v", ex)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "l.log")); !strings.Contains(string(b), "after restart") {
		t.Fatalf("logs after adoption: %q", b)
	}
	// Gone while the agent was away: the exit file answers.
	if p, err := c2.Adopt(context.Background(), "potluck-launch-ln-5", filepath.Join(dir, "l.exit")); err != nil || p == nil || p.Exit().Code != 137 {
		t.Fatal(p, err)
	}
	if p, err := c2.Adopt(context.Background(), "potluck-launch-ln-9", filepath.Join(dir, "none.exit")); p != nil || err != nil {
		t.Fatal(p, err)
	}
}
