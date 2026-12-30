package replay

// The replay of a busy fleet (R7.6): the snapshot's ready instances are
// loaded through the real scheduler on the nodes they had, in the order
// they became ready, and each is used at its last use, so a plan check
// meets the same instances, idle times and runs in flight as the
// recording. Nothing is launched: the launcher's children and the agents'
// launches only say they are ready.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/snapshot"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// ErrUnreplayable: the snapshot has busy profiles the replay cannot
// rebuild (Snapshot.Unreplayable).
var ErrUnreplayable = errors.New("replay: the snapshot has queued or not-ready profiles")

// shiftClock is the wall clock moved to the recording's times: Now is the
// wall clock plus an offset the replay sets, so loads and last uses happen
// at their recorded times. Timers run in real time.
type shiftClock struct{ off atomic.Int64 }

func (c *shiftClock) Now() time.Time { return time.Now().Add(time.Duration(c.off.Load())) }
func (c *shiftClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// set moves Now to t.
func (c *shiftClock) set(t time.Time) { c.off.Store(int64(time.Until(t))) }

// instanceTimes are an instance's recorded times, parsed.
type instanceTimes struct {
	in              snapshot.Instance
	ready, lastUsed time.Time
}

func timesOf(ins []snapshot.Instance) ([]instanceTimes, error) {
	var out []instanceTimes
	for _, in := range ins {
		r, err := time.Parse(time.RFC3339, in.ReadySince)
		if err != nil {
			return nil, fmt.Errorf("instance %s ready_since: %w", in.Profile, err)
		}
		u, err := time.Parse(time.RFC3339, in.LastUsed)
		if err != nil {
			return nil, fmt.Errorf("instance %s last_used: %w", in.Profile, err)
		}
		out = append(out, instanceTimes{in: in, ready: r, lastUsed: u})
	}
	return out, nil
}

// loadInstances rebuilds the snapshot's instances, then puts the clock at
// the recording's time and the nodes back at their recorded figures.
//
// The recorded figures are those of a fleet that holds the instances, so
// the loads run on the figures with the instances' budgets given back
// (what the nodes had before), and the recorded ones return after. A seed
// (Options.Seed) runs the other way round: its figures are before, and
// drop by the budgets the loads took.
func (e *Env) loadInstances(s *snapshot.Snapshot, v *view, clock *shiftClock, at time.Time, seed bool) error {
	ts, err := timesOf(s.Instances)
	if err != nil {
		return err
	}
	if !seed {
		held := map[core.NodeID]int{}
		for _, t := range ts {
			for _, n := range t.in.Nodes {
				held[core.NodeID(n.ID)] += n.BudgetMiB
			}
		}
		if err := e.setFigures(v, held); err != nil {
			return err
		}
	}
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].ready.Before(ts[j].ready) })
	// A live scheduler pre-warms its profiles' projections once its node
	// set has been the same for a while (prewarm.go), long before such a
	// recording; the replay lets that finish first, so no pre-warm pass
	// holds nodes while an instance loads.
	if len(ts) > 0 {
		clock.set(ts[0].ready.Add(-20 * time.Second)) // the clock started a minute before
		if err := e.drainPrewarm(); err != nil {
			return err
		}
	}
	for _, t := range ts {
		// the projection first, a minute before the load, so the load
		// meets nodes settled after the pass rather than racing it
		clock.set(t.ready.Add(-time.Minute))
		if err := e.project(t.in.Profile); err != nil {
			return err
		}
		clock.set(t.ready)
		if err := e.load(t.in); err != nil {
			return err
		}
	}
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].lastUsed.Before(ts[j].lastUsed) })
	for _, t := range ts {
		clock.set(t.lastUsed)
		if err := e.use(t.in); err != nil {
			return err
		}
	}
	clock.set(at)
	if seed {
		return e.dropFigures(v)
	}
	if err := e.setFigures(v, nil); err != nil {
		return err
	}
	return e.checkInstances(s.Instances)
}

// dropFigures lowers every node's free figure by the budgets the
// instances hold there.
func (e *Env) dropFigures(v *view) error {
	st, err := e.Sched.Status(context.Background())
	if err != nil {
		return err
	}
	drop := map[core.NodeID]int{}
	for _, in := range st.Instances {
		for _, n := range in.Nodes {
			drop[n.ID] -= n.BudgetMiB
		}
	}
	return e.setFigures(v, drop)
}

// drainPrewarm waits until no pass runs and the pre-warm set has stayed
// the same for prewarmQuietReads reads: each read is a step of the loop,
// and the pre-warm takes one profile a step (a profile whose placement has
// no free node now stays in the set).
func (e *Env) drainPrewarm() error {
	deadline := time.Now().Add(10 * time.Second)
	last, same := "", 0
	for time.Now().Before(deadline) {
		d, err := e.Sched.Needs(context.Background())
		if err != nil {
			return err
		}
		pw := d.Projection.Prewarm
		if pw == nil {
			return nil
		}
		now := strings.Join(pw.Pending, ",")
		if pw.Waiting == prewarmPassRuns || now != last {
			last, same = now, 0
		} else if same++; same >= prewarmQuietReads {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	return errors.New("replay: the projection pre-warm never settled")
}

// prewarmQuietReads is how many reads with no pass and the same pending
// set count as a settled pre-warm.
const prewarmQuietReads = 20

// prewarmPassRuns is the pre-warm's word for a pass that runs
// (PrewarmDoc.Waiting).
const prewarmPassRuns = "a projection pass runs"

// project runs llama.cpp's projection (the stand-in) of the placement a
// load of profile would take, and waits until it is in; a profile that
// needs none goes on.
func (e *Env) project(profile string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, err := e.Sched.Project(context.Background(), profile)
		switch {
		case err != nil:
			return err
		case r == scheduler.ProjectedAlready:
			return e.sync()
		case r != scheduler.ProjectStarted && r != scheduler.ProjectRunning:
			return nil // no pass can run now: the load runs its own
		}
		time.Sleep(time.Millisecond)
	}
	return fmt.Errorf("replay: the projection of %s never finished", profile)
}

// load loads one instance (on its pinned nodes when it was a load on
// chosen nodes) and waits until it is ready.
func (e *Env) load(in snapshot.Instance) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if len(in.PinnedNodes) > 0 {
		if err := e.Sched.LoadOn(ctx, in.Profile, in.PinnedNodes); err != nil {
			return fmt.Errorf("replay: load %s on %v: %w", in.Profile, in.PinnedNodes, err)
		}
	}
	l, err := e.Sched.Acquire(ctx, in.Profile)
	if err != nil {
		return fmt.Errorf("replay: load %s: %w", in.Profile, err)
	}
	l.Release()
	return e.sync()
}

// use gives an instance its last use: a run that ends now, or the runs
// in flight it had, held until Close.
func (e *Env) use(in snapshot.Instance) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for i := range max(in.InFlight, 1) {
		l, err := e.Sched.Acquire(ctx, in.Profile)
		if err != nil {
			return fmt.Errorf("replay: run %d of %s: %w", i+1, in.Profile, err)
		}
		if in.InFlight == 0 {
			l.Release()
			continue
		}
		e.leases = append(e.leases, l)
	}
	return e.sync() // a release is posted: let it land before the clock moves
}

// checkInstances: every instance is back on its recorded nodes with its
// recorded budgets, and has its recorded runs in flight.
func (e *Env) checkInstances(want []snapshot.Instance) error {
	st, err := e.Sched.Status(context.Background())
	if err != nil {
		return err
	}
	got := map[string]snapshot.Instance{}
	for _, in := range st.Instances {
		ri := snapshot.Instance{Profile: in.Profile, InFlight: in.InFlight, PinnedNodes: in.PinnedNodes}
		for _, n := range in.Nodes {
			ri.Nodes = append(ri.Nodes, snapshot.PlacedNode{ID: string(n.ID), BudgetMiB: n.BudgetMiB, Role: n.Role})
		}
		got[in.Profile] = ri
	}
	var diffs []string
	for _, w := range want {
		g, ok := got[w.Profile]
		switch {
		case !ok:
			diffs = append(diffs, w.Profile+": not running")
		case !reflect.DeepEqual(w.Nodes, g.Nodes) || w.InFlight != g.InFlight:
			diffs = append(diffs, fmt.Sprintf("%s: recorded nodes %v, %d in flight; replayed %v, %d", w.Profile, w.Nodes, w.InFlight, g.Nodes, g.InFlight))
		}
	}
	if len(diffs) > 0 {
		return fmt.Errorf("replay: the instances do not reproduce:\n  %s", strings.Join(diffs, "\n  "))
	}
	return nil
}

// setFigures gives the view the recorded figures plus extra MiB free per
// node (nil: the recorded figures) and waits until the scheduler has read
// them: its loop reads the view on the change, and a plan check, which
// runs on the loop after it, returns once that step is done.
func (e *Env) setFigures(v *view, extra map[core.NodeID]int) error {
	v.set(extra)
	deadline := time.Now().Add(10 * time.Second)
	for !v.seen() {
		if time.Now().After(deadline) {
			return errors.New("replay: the scheduler never read the nodes' new figures")
		}
		time.Sleep(time.Millisecond)
	}
	return e.sync()
}

// sync returns once the scheduler's loop has handled every event posted
// before it: a read query (here the engine uses, which changes nothing)
// runs on the loop, after them.
func (e *Env) sync() error {
	_, err := e.Sched.EngineUses(context.Background())
	return err
}

// ---- the launches that only say they are ready ----

// readyProber answers a pre-flight with the node's figures in the view.
type readyProber struct{ v *view }

func (p readyProber) Probe(_ context.Context, addr string) (instance.ProbeResult, error) {
	for _, n := range p.v.nodesNow() {
		if n.Addr == addr {
			return instance.ProbeResult{TotalMiB: n.TotalMiB, FreeMiB: n.FreeMiB}, nil
		}
	}
	return instance.ProbeResult{}, fmt.Errorf("replay: no node at %s", addr)
}

// readyLauncher starts children that are healthy at once and end when
// stopped.
type readyLauncher struct{ port atomic.Int32 }

func (l *readyLauncher) Start(spec instance.StartSpec) (instance.Child, error) {
	port := 40000 + int(l.port.Add(1))
	argv, err := spec.Build(port)
	if err != nil {
		return nil, err
	}
	return &readyChild{port: port, argv: argv, exited: make(chan instance.ExitStatus, 1)}, nil
}

type readyChild struct {
	port   int
	argv   []string
	once   sync.Once
	exited chan instance.ExitStatus
}

func (c *readyChild) Port() int                          { return c.port }
func (c *readyChild) PID() int                           { return 0 }
func (c *readyChild) Argv() []string                     { return c.argv }
func (c *readyChild) WaitHealthy(context.Context) error  { return nil }
func (c *readyChild) Exited() <-chan instance.ExitStatus { return c.exited }
func (c *readyChild) Tail(int) []string                  { return nil }
func (c *readyChild) Load() engine.LoadStats             { return engine.LoadStats{} }
func (c *readyChild) Stop(instance.StopMode) {
	c.once.Do(func() { c.exited <- instance.ExitStatus{Code: 0, Requested: true}; close(c.exited) })
}

// readyWorkers: every agent launch is ready at once.
type readyWorkers struct{ n atomic.Int64 }

func (w *readyWorkers) Launch(_ context.Context, spec scheduler.WorkerLaunchSpec, _ func(scheduler.WorkerReport)) scheduler.WorkerResult {
	r := scheduler.WorkerResult{LaunchIDs: map[core.NodeID]string{}, Addrs: map[core.NodeID]string{}}
	for _, t := range spec.Workers {
		r.LaunchIDs[t.Node] = fmt.Sprintf("replay-%d", w.n.Add(1))
		r.Addrs[t.Node] = t.Addr
	}
	return r
}
func (*readyWorkers) Stop(uint64, []core.NodeID) {}
func (*readyWorkers) ForceNode(core.NodeID)      {}
func (*readyWorkers) LoadDone(uint64)            {}
