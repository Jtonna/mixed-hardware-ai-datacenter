package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Container runs a generic launch's image as a container of the machine's
// container engine (agent contract 6.17), the third runner beside Systemd
// and Child. A container is named potluck-<launch_id>, carries the label
// LabelUnit with the launch unit name (that label, not the name alone,
// is how the runner finds its containers again: other software may name
// containers potluck-*), always has a hard memory limit, gets the GPUs
// when the engine has the Nvidia runtime, has its model sources mounted
// read-only and its port published on the node's address. Its output is
// relayed into the launch log as a child's is. Stopping kills and removes
// it. Containers outlive the agent, so a restarted agent adopts them.
type Container struct {
	Engine ContainerEngine
	// Nvidia: the engine has the Nvidia runtime, so containers get the GPUs
	// (read under mu; SetNvidia).
	Nvidia bool
	Logger *slog.Logger
	// NetworkMode is the agent's --container-network self mode
	// ("container:<the agent's own id>"; "": publish). Set before the first
	// Start or Adopt. In that mode a container found at Adopt is in the
	// namespace of an earlier run of the agent's container (a restart makes
	// a new one), so nothing can reach it: Adopt removes it.
	NetworkMode string

	mu        sync.Mutex
	node      string // LabelNode of this agent's containers (SetNode)
	procs     map[string]*containerProc
	adoptLogs map[string]string // unit -> launch log, for Adopt
	// startMu keeps Sweep apart from a container that is being started or
	// adopted: Start and Adopt hold it for reading from their first engine
	// call until the container is in procs (or they failed), Sweep holds it
	// for writing from its List to its last Remove. So a sweep never sees a
	// container between Create and watch. Starts share it with each other;
	// a start waits only while a sweep runs (once at agent start, at most
	// its 30 s context).
	startMu sync.RWMutex
}

// LabelUnit is the container label that holds the launch unit name.
const LabelUnit = "potluck.launch_unit"

// LabelNode is the container label that holds the node id of the agent
// that started the container: an agent lists, resets and sweeps only its own
// node's containers, never another agent's on the same engine.
const LabelNode = "potluck.node"

// ContainerNamePrefix is the name prefix of the runner's containers.
const ContainerNamePrefix = "potluck-"

// ContainerName is the container name of a launch unit: potluck-<launch_id>.
func ContainerName(unit string) string {
	return ContainerNamePrefix + strings.TrimPrefix(unit, agentproto.LaunchUnitPrefix)
}

// ErrNoContainer is returned by a ContainerEngine for a container that does
// not exist.
var ErrNoContainer = errors.New("no such container")

// ContainerSpec is one container to create.
type ContainerSpec struct {
	Name   string
	Image  string // by digest
	Cmd    []string
	Env    []string
	Labels map[string]string
	// Binds are read-only bind mounts; Source is the engine machine's path.
	Binds []Bind
	// Files are written into the container after it is created and before
	// it starts.
	Files       []File
	Ports       []int // published as BindAddr:p -> p/tcp
	BindAddr    string
	MemoryBytes int64 // hard limit, swap included (no swap beyond it)
	GPU         bool  // all Nvidia GPUs
	ShmBytes    int64 // /dev/shm size; 0: the engine's default
	OOMScoreAdj int
	// NetworkMode "container:<id>": join that container's network
	// namespace and publish nothing (Ports must be empty).
	NetworkMode string
}

// File is one file written into a container before it starts. Path is
// absolute inside the container; its parent folders are made 0755.
type File struct {
	Path string
	Mode os.FileMode
	Data []byte
}

// ContainerState is what the engine says of a container.
type ContainerState struct {
	ID, Name  string
	Running   bool
	ExitCode  int
	OOMKilled bool
	Pid       int
	Labels    map[string]string
}

// ContainerEngine is the part of a container engine the runner uses. The
// real one is DockerEngine (Docker's HTTP API on its unix socket); tests
// use a fake.
type ContainerEngine interface {
	Ping(ctx context.Context) error
	// HasNvidiaRuntime reports whether containers can be given Nvidia GPUs.
	HasNvidiaRuntime(ctx context.Context) (bool, error)
	// Create pulls the image when it is not present, creates the container
	// and writes s.Files into it; it returns its id.
	Create(ctx context.Context, s ContainerSpec) (string, error)
	Start(ctx context.Context, id string) error
	Kill(ctx context.Context, id, signal string) error
	// Inspect takes an id or a name; ErrNoContainer when none.
	Inspect(ctx context.Context, idOrName string) (ContainerState, error)
	// Wait blocks until the container has stopped and returns its code.
	Wait(ctx context.Context, id string) (int, error)
	// Remove removes the container, killing it first if it runs.
	Remove(ctx context.Context, id string) error
	// List lists the containers that carry label, running or not.
	List(ctx context.Context, label string) ([]ContainerState, error)
	// Logs copies the container's stdout and stderr from since (zero: from
	// the start) to w, following until the container stops or ctx ends.
	Logs(ctx context.Context, id string, since time.Time, w io.Writer) error
}

// NewContainer returns a Container runner on engine.
func NewContainer(engine ContainerEngine, nvidia bool, l *slog.Logger) *Container {
	if l == nil {
		l = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Container{Engine: engine, Nvidia: nvidia, Logger: l, procs: map[string]*containerProc{}}
}

// SetNode sets the node id put in LabelNode of new containers; List and
// Sweep then see only containers of that node.
func (c *Container) SetNode(id string) { c.mu.Lock(); c.node = id; c.mu.Unlock() }

func (c *Container) nodeID() string { c.mu.Lock(); defer c.mu.Unlock(); return c.node }

// SetNvidia records whether the engine has the Nvidia runtime.
func (c *Container) SetNvidia(on bool) { c.mu.Lock(); c.Nvidia = on; c.mu.Unlock() }

// Kind implements Runner.
func (*Container) Kind() string { return "container" }

// Survives implements Runner: containers outlive the agent.
func (*Container) Survives() bool { return true }

var imageDigestRE = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

type containerProc struct {
	c        *Container
	unit, id string
	exitPath string
	mu       sync.Mutex
	pid      int
	done     chan struct{}
	exit     Exit
}

func (p *containerProc) Unit() string          { return p.unit }
func (p *containerProc) PID() int              { p.mu.Lock(); defer p.mu.Unlock(); return p.pid }
func (p *containerProc) Done() <-chan struct{} { return p.done }
func (p *containerProc) Exit() Exit            { <-p.done; return p.exit }

func (p *containerProc) Signal(sig osx.Sig) error {
	select {
	case <-p.done:
		return nil
	default:
	}
	name := osx.SignalName(int(sig))
	if name == "" {
		name = fmt.Sprint(int(sig))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := p.c.Engine.Kill(ctx, p.id, name)
	if errors.Is(err, ErrNoContainer) {
		return nil
	}
	return err
}

// exitOf turns an engine exit code into an Exit (a container killed by a
// signal exits 128+n, as a shell reports it).
func exitOf(code int, oom bool) Exit {
	e := Exit{Known: true, Code: code, OOM: oom}
	if code > 128 && code < 128+65 {
		e.Signal = osx.SignalName(code - 128)
	}
	return e
}

func writeExitFile(path string, e Exit) {
	if path == "" || !e.Known {
		return
	}
	kind, status := "exited", fmt.Sprint(e.Code)
	if e.Signal != "" {
		kind, status = "killed", e.Signal
	}
	_ = os.WriteFile(path, []byte(kind+" "+status+"\n"), 0o644)
}

// Start implements Runner.
func (c *Container) Start(ctx context.Context, s Spec) (Proc, error) {
	c.startMu.RLock()
	defer c.startMu.RUnlock()
	if !imageDigestRE.MatchString(s.Image) {
		return nil, fmt.Errorf("image %q is not named by digest (<repo>@sha256:<64 hex>); tags are refused", s.Image)
	}
	if s.MemoryLimitBytes <= 0 {
		return nil, errors.New("a container needs a memory limit; none was given")
	}
	if s.NetworkMode != "" && len(s.Ports) > 0 {
		return nil, fmt.Errorf("network mode %q publishes nothing; ports %v were asked for", s.NetworkMode, s.Ports)
	}
	name := ContainerName(s.Unit)
	if st, err := c.Engine.Inspect(ctx, name); err == nil {
		if st.Running {
			return nil, ErrExists
		}
		if err := c.Engine.Remove(ctx, st.ID); err != nil && !errors.Is(err, ErrNoContainer) {
			return nil, fmt.Errorf("remove the old container %s: %w", name, err)
		}
	} else if !errors.Is(err, ErrNoContainer) {
		return nil, err
	}
	var logf *os.File
	if s.LogPath != "" {
		f, err := os.OpenFile(s.LogPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		logf = f
	}
	c.mu.Lock()
	nvidia, node := c.Nvidia, c.node
	c.mu.Unlock()
	labels := map[string]string{LabelUnit: s.Unit}
	if node != "" {
		labels[LabelNode] = node
	}
	spec := ContainerSpec{Name: name, Image: s.Image, Cmd: s.Args, Env: s.Env,
		Labels: labels, Binds: s.Mounts, Files: s.Files, Ports: s.Ports, BindAddr: s.BindAddr,
		MemoryBytes: s.MemoryLimitBytes, GPU: s.GPU && nvidia, ShmBytes: s.ShmBytes, OOMScoreAdj: s.OOMScoreAdjust,
		NetworkMode: s.NetworkMode}
	id, err := c.Engine.Create(ctx, spec)
	if err != nil {
		if logf != nil {
			logf.Close()
		}
		return nil, err
	}
	if err := c.Engine.Start(ctx, id); err != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		c.Engine.Remove(rctx, id)
		cancel()
		if logf != nil {
			logf.Close()
		}
		return nil, err
	}
	p := &containerProc{c: c, unit: s.Unit, id: id, exitPath: s.ExitPath, done: make(chan struct{})}
	if st, err := c.Engine.Inspect(ctx, id); err == nil {
		p.pid = st.Pid
	}
	c.watch(p, logf, time.Time{})
	return p, nil
}

// watch relays the logs to logf (closed at the end), waits for the exit,
// records it, removes the container and closes done.
func (c *Container) watch(p *containerProc, logf *os.File, since time.Time) {
	c.mu.Lock()
	c.procs[p.unit] = p
	c.mu.Unlock()
	logsDone := make(chan struct{})
	lctx, lcancel := context.WithCancel(context.Background())
	go func() {
		defer close(logsDone)
		if logf == nil {
			return
		}
		defer logf.Close()
		if err := c.Engine.Logs(lctx, p.id, since, logf); err != nil && lctx.Err() == nil {
			c.Logger.Warn("container logs", "unit", p.unit, "err", err)
		}
	}()
	go func() {
		code, err := -1, error(nil)
		for {
			code, err = c.Engine.Wait(context.Background(), p.id)
			if err == nil || errors.Is(err, ErrNoContainer) {
				break
			}
			c.Logger.Warn("container wait", "unit", p.unit, "err", err)
			time.Sleep(time.Second)
		}
		e := Exit{}
		ictx, icancel := context.WithTimeout(context.Background(), 10*time.Second)
		if st, ierr := c.Engine.Inspect(ictx, p.id); ierr == nil {
			e = exitOf(st.ExitCode, st.OOMKilled)
		} else if err == nil {
			e = exitOf(code, false)
		}
		icancel()
		// The logs end with the container; give the relay a moment for the
		// last lines, then stop it.
		select {
		case <-logsDone:
		case <-time.After(2 * time.Second):
			lcancel()
			<-logsDone
		}
		lcancel()
		rctx, rcancel := context.WithTimeout(context.Background(), 20*time.Second)
		if rerr := c.Engine.Remove(rctx, p.id); rerr != nil && !errors.Is(rerr, ErrNoContainer) {
			c.Logger.Warn("container remove", "unit", p.unit, "err", rerr)
		}
		rcancel()
		writeExitFile(p.exitPath, e)
		p.mu.Lock()
		p.exit = e
		p.mu.Unlock()
		close(p.done)
		c.mu.Lock()
		if c.procs[p.unit] == p {
			delete(c.procs, p.unit)
		}
		delete(c.adoptLogs, p.unit)
		c.mu.Unlock()
	}()
}

// Adopt implements Runner: the container of unit, running or ended while
// the agent was away; nil when there is none and no exit file.
func (c *Container) Adopt(ctx context.Context, unit, exitPath string) (Proc, error) {
	c.startMu.RLock()
	defer c.startMu.RUnlock()
	c.mu.Lock()
	if p := c.procs[unit]; p != nil {
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()
	st, err := c.Engine.Inspect(ctx, ContainerName(unit))
	if errors.Is(err, ErrNoContainer) {
		if b, rerr := os.ReadFile(exitPath); exitPath != "" && rerr == nil {
			p := &containerProc{c: c, unit: unit, exitPath: exitPath, done: make(chan struct{}), exit: ParseExitFile(string(b))}
			close(p.done)
			return p, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.Labels[LabelUnit] != unit {
		return nil, nil // a container of that name that is not ours
	}
	if c.NetworkMode != "" {
		// It joined the namespace of an earlier run of the agent's
		// container: unreachable now. It is removed and ends unknown.
		if st.Running {
			if err := c.Engine.Kill(ctx, st.ID, "KILL"); err != nil && !errors.Is(err, ErrNoContainer) {
				c.Logger.Warn("container kill", "unit", unit, "err", err)
			}
		}
		if err := c.Engine.Remove(ctx, st.ID); err != nil && !errors.Is(err, ErrNoContainer) {
			return nil, fmt.Errorf("remove %s, left in an earlier network namespace: %w", st.Name, err)
		}
		c.Logger.Warn("engine container removed: it was in the network namespace of an earlier run of this agent's container",
			"unit", unit, "container", st.Name, "was_running", st.Running)
		p := &containerProc{c: c, unit: unit, id: st.ID, exitPath: exitPath, done: make(chan struct{})}
		close(p.done)
		return p, nil
	}
	p := &containerProc{c: c, unit: unit, id: st.ID, exitPath: exitPath, pid: st.Pid, done: make(chan struct{})}
	var logf *os.File
	if st.Running {
		// Lines from now on; the log file already holds those relayed
		// before the restart.
		logf = c.adoptLog(unit)
	}
	c.watch(p, logf, time.Now())
	return p, nil
}

// LogAdopter is a runner that relays a re-adopted process's output: the
// caller names the log file before Adopt (Adopt has no Spec).
type LogAdopter interface {
	SetAdoptLog(unit, logPath string)
}

// SetAdoptLog implements LogAdopter.
func (c *Container) SetAdoptLog(unit, logPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.adoptLogs == nil {
		c.adoptLogs = map[string]string{}
	}
	c.adoptLogs[unit] = logPath
}

func (c *Container) adoptLog(unit string) *os.File {
	c.mu.Lock()
	path := c.adoptLogs[unit]
	c.mu.Unlock()
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	return f
}

// List implements Runner: the running containers of this runner whose unit
// starts with prefix.
func (c *Container) List(ctx context.Context, prefix string) ([]string, error) {
	cs, err := c.Engine.List(ctx, LabelUnit)
	if err != nil {
		return nil, err
	}
	node := c.nodeID()
	var out []string
	for _, st := range cs {
		u := st.Labels[LabelUnit]
		if st.Running && strings.HasPrefix(u, prefix) && c.ours(st, node) {
			out = append(out, u)
		}
	}
	return out, nil
}

// ours reports whether a listed container is one of this runner's: the unit
// label, the name made from it, and (once the node is known) this node's
// LabelNode.
func (c *Container) ours(st ContainerState, node string) bool {
	u := st.Labels[LabelUnit]
	if u == "" || strings.TrimPrefix(st.Name, "/") != ContainerName(u) {
		return false
	}
	return node == "" || st.Labels[LabelNode] == node
}

// Sweep removes this node's containers that no launch names: keep is the
// unit of the launch the agent re-adopted ("" for none), and a container this
// process watches is never touched. A containerised agent loses its state dir
// at an update or a rollback, so a running engine container would otherwise
// keep its GPU, memory and port with no agent watching it. Only containers
// that carry this node's LabelNode are touched (SetNode first; without a node
// nothing is swept). It returns the units removed.
func (c *Container) Sweep(ctx context.Context, keep string) ([]string, error) {
	node := c.nodeID()
	if node == "" {
		return nil, errors.New("the node id is not known yet")
	}
	c.startMu.Lock()
	defer c.startMu.Unlock()
	cs, err := c.Engine.List(ctx, LabelUnit)
	if err != nil {
		return nil, err
	}
	var out []string
	var errs []error
	for _, st := range cs {
		u := st.Labels[LabelUnit]
		if u == keep || !c.ours(st, node) {
			continue
		}
		c.mu.Lock()
		watched := c.procs[u] != nil
		c.mu.Unlock()
		if watched {
			continue
		}
		if st.Running {
			if err := c.Engine.Kill(ctx, st.ID, "KILL"); err != nil && !errors.Is(err, ErrNoContainer) {
				c.Logger.Warn("orphan container kill", "unit", u, "err", err)
			}
		}
		if err := c.Engine.Remove(ctx, st.ID); err != nil && !errors.Is(err, ErrNoContainer) {
			errs = append(errs, fmt.Errorf("remove %s: %w", st.Name, err))
			continue
		}
		c.Logger.Warn("orphan engine container removed: no launch names it", "unit", u, "container", st.Name, "was_running", st.Running)
		out = append(out, u)
	}
	return out, errors.Join(errs...)
}

// Stop implements Runner: kill and remove the unit's container.
func (c *Container) Stop(ctx context.Context, unit string) error {
	st, err := c.Engine.Inspect(ctx, ContainerName(unit))
	if errors.Is(err, ErrNoContainer) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Labels[LabelUnit] != unit {
		return nil
	}
	if st.Running {
		if err := c.Engine.Kill(ctx, st.ID, "KILL"); err != nil && !errors.Is(err, ErrNoContainer) {
			c.Logger.Warn("container kill", "unit", unit, "err", err)
		}
	}
	if err := c.Engine.Remove(ctx, st.ID); err != nil && !errors.Is(err, ErrNoContainer) {
		return err
	}
	return nil
}
