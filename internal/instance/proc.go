package instance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Defaults for ProcessLauncher fields left at zero.
const (
	DefaultStopGrace      = 10 * time.Second
	DefaultTailLines      = 200
	DefaultHealthInterval = 250 * time.Millisecond
)

// ProcessLauncher is the real Launcher: it runs children with os/exec.
type ProcessLauncher struct {
	Ports          *PortAllocator // required
	Env            []string       // base environment; nil means os.Environ()
	StopGrace      time.Duration  // SIGTERM to SIGKILL delay; 0 means DefaultStopGrace
	TailLines      int            // output lines kept; 0 means DefaultTailLines
	HealthInterval time.Duration  // health poll period; 0 means DefaultHealthInterval

	// LogDir, when set, receives one file per start holding the child's
	// complete stdout and stderr; LogKeep (0 means DefaultLogKeep) is how many
	// of our files to keep there. A failure to create or write a file is
	// logged once (to Logger, default slog.Default) and never fails a start.
	LogDir  string
	LogKeep int
	Logger  *slog.Logger

	// Tap, when set, is called once per start and gets a copy of every line
	// of the child's output (CR-10: Potluck's own sender, internal/selflog).
	// Its Line is called from the goroutines that copy the child's stdout
	// and stderr, before the line reaches the log file, so it must never
	// wait: a slow Line would fill the child's pipe and hold the child up.
	// Close is called once, after the last line.
	Tap func(profile string, instanceID uint64, instanceKey string) ChildTap

	warnOnce sync.Once

	liveMu sync.Mutex
	live   map[*proc]struct{} // started and not yet reaped (KillAll)
}

// KillAll kills every child this launcher started that has not been reaped
// yet. It is the scheduler's fatal path: the loop that knows the children
// may be dead, and the children run in their own process groups, so they
// would outlive the process otherwise. It does not wait.
func (l *ProcessLauncher) KillAll() int {
	var ps []*proc
	func() {
		l.liveMu.Lock()
		defer supervise.Unlocked("instance", l.liveMu.Unlock)
		ps = make([]*proc, 0, len(l.live))
		for p := range l.live {
			ps = append(ps, p)
		}
	}()
	for _, p := range ps {
		p.Stop(StopKill)
	}
	return len(ps)
}

func (l *ProcessLauncher) track(p *proc, on bool) {
	l.liveMu.Lock()
	defer supervise.Unlocked("instance", l.liveMu.Unlock)
	if !on {
		delete(l.live, p)
		return
	}
	if l.live == nil {
		l.live = map[*proc]struct{}{}
	}
	l.live[p] = struct{}{}
}

var _ Launcher = (*ProcessLauncher)(nil)

// Start implements Launcher.
func (l *ProcessLauncher) Start(spec StartSpec) (Child, error) {
	if l.Ports == nil {
		return nil, errors.New("instance: ProcessLauncher has no port allocator")
	}
	if spec.Build == nil {
		return nil, errors.New("instance: StartSpec has no Build")
	}
	port, err := l.Ports.Acquire()
	if err != nil {
		return nil, err
	}
	argv, err := spec.Build(port)
	if err == nil && len(argv) == 0 {
		err = errors.New("empty argv")
	}
	var extraEnv []string
	if err == nil && spec.BuildEnv != nil {
		extraEnv, err = spec.BuildEnv(port)
	}
	if err != nil {
		l.Ports.Release(port)
		return nil, fmt.Errorf("instance: building command: %w", err)
	}

	base := l.Env
	if base == nil {
		base = os.Environ()
	}
	if spec.Environ != nil {
		base = spec.Environ
	}
	tail := l.TailLines
	if tail <= 0 {
		tail = DefaultTailLines
	}
	p := &proc{
		ports:    l.Ports,
		port:     port,
		argv:     argv,
		health:   spec.HealthPath,
		key:      spec.HealthKey,
		after:    spec.AfterExit,
		interval: l.HealthInterval,
		grace:    l.StopGrace,
		ring:     newRing(tail),
		done:     make(chan struct{}),
		exitCh:   make(chan ExitStatus, 1),
	}
	if spec.ReadMemory {
		p.load = newLoadLog()
	}
	if p.health == "" {
		p.health = "/health"
	}
	if !strings.HasPrefix(p.health, "/") {
		p.health = "/" + p.health
	}
	if p.interval <= 0 {
		p.interval = DefaultHealthInterval
	}
	if p.grace <= 0 {
		p.grace = DefaultStopGrace
	}
	var tap ChildTap
	if l.Tap != nil {
		tap = l.Tap(spec.Profile, spec.InstanceID, spec.InstanceKey)
	}
	sink := func(stream string) func(string) {
		return func(line string) {
			if spec.MaskLine != nil {
				line = spec.MaskLine(line)
				if p.logSink != nil {
					p.logSink.Write([]byte(line + "\n"))
				}
			}
			p.ring.Add(line)
			if p.load != nil {
				p.load.Feed(line)
			}
			if tap != nil {
				tap.Line(stream, line)
			}
		}
	}
	p.stdout, p.stderr = NewLineWriter(sink("stdout")), NewLineWriter(sink("stderr"))
	p.tap = tap

	env := overrideEnv(scrubEnv(base), spec.Env)
	if len(extraEnv) > 0 {
		env = overrideEnv(env, extraEnv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	var started func(bool)
	if spec.Wrap != nil {
		w, err := spec.Wrap(argv, env)
		if err == nil && len(w.Argv) == 0 {
			err = errors.New("empty wrapper command")
		}
		if err != nil {
			l.Ports.Release(port)
			return nil, fmt.Errorf("instance: wrapping %s: %w", argv[0], err)
		}
		cmd = exec.Command(w.Argv[0], w.Argv[1:]...)
		cmd.Env, cmd.ExtraFiles, started = w.Env, w.ExtraFiles, w.Started
	}
	cmd.Stdout, cmd.Stderr = p.stdout, p.stderr
	if sink := l.openChildLog(spec.Profile, spec.InstanceID); sink != nil {
		p.logSink = sink
		if spec.MaskLine == nil { // else the masked lines are written (sink above)
			cmd.Stdout, cmd.Stderr = io.MultiWriter(p.stdout, sink), io.MultiWriter(p.stderr, sink)
		}
	}
	cmd.WaitDelay = 2 * time.Second // never hang on pipes inherited by strays
	prepare(cmd)
	if spec.RunAs != nil {
		if err := runAs(cmd, *spec.RunAs); err != nil {
			if p.logSink != nil {
				p.logSink.Close()
			}
			if started != nil {
				started(false)
			}
			l.Ports.Release(port)
			return nil, fmt.Errorf("instance: starting %s: %w", argv[0], err)
		}
	}
	err = cmd.Start()
	if started != nil {
		started(err == nil)
	}
	if err != nil {
		if p.logSink != nil {
			p.logSink.Close()
		}
		l.Ports.Release(port)
		return nil, fmt.Errorf("instance: starting %s: %w", argv[0], err)
	}
	p.cmd = cmd
	p.untrack = func() { l.track(p, false) }
	l.track(p, true)
	go supervise.Once("instance.reap", p.wait, nil) // wait's own finisher publishes the exit on a failure
	return p, nil
}

// proc implements Child.
type proc struct {
	cmd      *exec.Cmd
	ports    *PortAllocator
	port     int
	argv     []string
	health   string
	key      string // StartSpec.HealthKey
	after    func() // StartSpec.AfterExit
	afterRun sync.Once
	interval time.Duration
	grace    time.Duration
	ring     *ring
	stdout   *LineWriter
	stderr   *LineWriter
	logSink  *fileSink // nil when the child has no log file
	tap      ChildTap  // nil without ProcessLauncher.Tap
	load     *loadLog  // nil without StartSpec.ReadMemory
	untrack  func()    // leaves the launcher's live set (KillAll)

	mu      sync.Mutex
	stopReq bool // Stop was called
	termed  bool // graceful signal sent
	killed  bool // kill sent
	reaped  bool // cmd.Wait returned; no more signals

	done   chan struct{} // closed once status is final
	status ExitStatus
	exitCh chan ExitStatus
}

func (p *proc) Port() int { return p.port }

// APIKey is instance.Keyed: StartSpec.HealthKey, "" for llama and command
// children.
func (p *proc) APIKey() string { return p.key }
func (p *proc) PID() int       { return p.cmd.Process.Pid }
func (p *proc) Argv() []string { return append([]string(nil), p.argv...) }
func (p *proc) LogFile() string {
	if p.logSink == nil {
		return ""
	}
	return p.logSink.path
}
func (p *proc) Tail(n int) []string { return p.ring.Last(n) }

// ReportedMem is instance.MemReporter.
func (p *proc) ReportedMem() []DeviceMem {
	if p.load == nil {
		return nil
	}
	return p.load.Snapshot()
}

func (p *proc) Exited() <-chan ExitStatus { return p.exitCh }

// wait reaps the child, finalises its status, releases the port, and then
// publishes the exit. It is the only place the child is waited on.
//
// A failure part way (in a line writer's or a tap's Close) still finishes:
// the deferred finisher marks the child reaped, releases the port, closes
// done and delivers an exit with Err set, so the core gets its exit event.
func (p *proc) wait() {
	var released, doneClosed, published bool
	defer func() {
		if published {
			return
		}
		func() {
			p.mu.Lock()
			defer supervise.Unlocked("instance", p.mu.Unlock)
			p.reaped = true
		}()
		p.status.Err = errors.New("internal error while reaping the child")
		p.afterExit()
		if p.untrack != nil {
			p.untrack()
		}
		if !released {
			p.ports.Release(p.port)
		}
		if !doneClosed {
			close(p.done)
		}
		p.exitCh <- p.status
		close(p.exitCh)
	}()
	err := p.cmd.Wait()
	p.afterExit()
	var requested bool
	func() {
		p.mu.Lock()
		defer supervise.Unlocked("instance", p.mu.Unlock)
		p.reaped = true
		supervise.Point("instance.reaped", p) // test hook, under p.mu
		requested = p.stopReq
	}()
	supervise.Point("instance.reap", p)
	p.stdout.Close()
	p.stderr.Close()
	if p.logSink != nil {
		p.logSink.Close()
	}
	if p.tap != nil {
		p.tap.Close()
	}

	st := ExitStatus{Requested: requested, Tail: p.ring.Lines()}
	if ps := p.cmd.ProcessState; ps != nil {
		st.Code = ps.ExitCode()
		st.Signal = exitSignal(ps)
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		st.Err = err
	}
	p.status = st
	if p.untrack != nil {
		p.untrack()
	}
	p.ports.Release(p.port)
	released = true
	close(p.done)
	doneClosed = true
	published = true
	p.exitCh <- st
	close(p.exitCh)
}

// afterExit runs StartSpec.AfterExit once.
func (p *proc) afterExit() {
	if p.after != nil {
		p.afterRun.Do(p.after)
	}
}

// Stop implements Child.
func (p *proc) Stop(mode StopMode) {
	p.mu.Lock()
	defer supervise.Unlocked("instance", p.mu.Unlock)
	if p.reaped {
		return
	}
	p.stopReq = true
	if mode == StopKill {
		if !p.killed {
			p.killed = true
			terminate(p.cmd.Process, false)
		}
		return
	}
	if p.termed || p.killed {
		return
	}
	p.termed = true
	terminate(p.cmd.Process, true)
	go supervise.Once("instance.grace_kill", func() {
		t := time.NewTimer(p.grace)
		defer t.Stop()
		select {
		case <-p.done:
		case <-t.C:
			p.Stop(StopKill)
		}
	}, nil)
}

// WaitHealthy implements Child.
func (p *proc) WaitHealthy(ctx context.Context) error {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", p.port, p.health)
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	for {
		select {
		case <-p.done:
			return p.exitedErr()
		default:
		}
		if req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil); err == nil {
			if p.key != "" {
				req.Header.Set("Authorization", "Bearer "+p.key)
			}
			if resp, err := client.Do(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
		}
		t := time.NewTimer(p.interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-p.done:
			t.Stop()
			return p.exitedErr()
		case <-t.C:
		}
	}
}

func (p *proc) exitedErr() error {
	return fmt.Errorf("%w: %s", ErrChildExited, p.status)
}

// ChildTap receives a copy of a child's output, line by line
// (ProcessLauncher.Tap). Line must return at once.
type ChildTap interface {
	Line(stream, text string)
	Close()
}
