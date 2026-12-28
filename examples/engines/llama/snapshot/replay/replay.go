// Package replay re-runs a snapshot's plans offline: a real scheduler and
// its API over a view of the snapshot's nodes, the snapshot's
// configuration, and the needs its plans report, with nothing launched.
// A plan check (POST /api/plan) then answers from exactly the facts the
// recording saw, so the Go placement must reproduce the recorded plans
// (the self-check), and a script profile added to the configuration plans
// against the same facts (the differential). A busy fleet's ready
// instances are rebuilt first (busy.go).
package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/snapshot"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/api"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// Env is a replayed scheduler.
type Env struct {
	Cfg    *config.Config
	Sched  *scheduler.Scheduler
	API    http.Handler
	leases []*scheduler.Lease // the recorded runs in flight
	stop   func()
}

// Options change what is replayed.
type Options struct {
	// Edit changes the configuration document before it is built (say, a
	// script profile added for the differential).
	Edit func(doc *config.Document)
	// Needs are the base needs by profile; nil takes them from the
	// recorded plans (need_mib, measured, required_mib).
	Needs map[string]placer.Need
	// Projector stands in for llama-fit-params; nil is SplitProjector over
	// the profiles' needs_mib (the fixtures' rule, see SplitProjector).
	Projector scheduler.Projector
	// Seed builds a fleet to record rather than replaying a recording (the
	// synthetic snapshots): the nodes' figures are before the instances,
	// whose nodes and budgets are whatever the loads give them, and the
	// nodes' free figures drop by those budgets after, as an agent reports
	// a load.
	Seed bool
}

// New starts a replay of s. Close it when done.
func New(s *snapshot.Snapshot, o Options) (*Env, error) {
	if u := s.Unreplayable(); len(u) > 0 {
		return nil, fmt.Errorf("%w: %v", ErrUnreplayable, u)
	}
	doc, err := config.ParseDocument(s.Config)
	if err != nil {
		return nil, err
	}
	if o.Edit != nil {
		o.Edit(doc)
	}
	cfg, err := config.Build(doc, config.Bootstrap{ModelsDir: "/models"}, config.Options{FileExists: func(string) bool { return true }})
	if err != nil {
		return nil, err
	}
	needs := o.Needs
	if needs == nil {
		if needs, err = NeedsOf(s); err != nil {
			return nil, err
		}
	}
	at, err := time.Parse(time.RFC3339, s.Source.RecordedAt)
	if err != nil {
		return nil, fmt.Errorf("snapshot recorded_at: %w", err)
	}
	view := newView(s.Nodes, at)
	clock := &shiftClock{}
	clock.set(startOf(s, at)) // the core's time never runs back: start before the first load
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	so := scheduler.Options{View: view, Clock: clock, Prober: readyProber{view}, Launcher: &readyLauncher{}, Logger: quiet,
		Needs: scheduler.NeedFunc(func(p *core.Profile) (scheduler.NeedInfo, error) {
			if n, ok := needs[p.Name]; ok {
				return scheduler.NeedInfo{Need: n, FileBytes: fileBytes(p)}, nil
			}
			return scheduler.NeedInfo{Need: placer.Measured(p.NeedsMiB), FileBytes: fileBytes(p)}, nil
		})}
	if cfg.AgentsMode() {
		so.Workers = &readyWorkers{}
	}
	so.Projector = o.Projector
	if so.Projector == nil {
		so.Projector = SplitProjector(cfg)
	}
	so.LlamaBuild, so.FitParamsBin, so.FitParamsBuild = replayBuild, "llama-fit-params", replayBuild
	sched, err := scheduler.New(cfg, so)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sched.Run(ctx); close(done) }()
	a := api.New(cfg, sched, api.Options{Logger: quiet})
	e := &Env{Cfg: cfg, Sched: sched, API: a, stop: func() { cancel(); <-done; a.Close() }}
	if err := e.waitView(len(s.Nodes)); err != nil {
		e.Close()
		return nil, err
	}
	if len(s.Instances) > 0 {
		if err := e.loadInstances(s, view, clock, at, o.Seed); err != nil {
			e.Close()
			return nil, err
		}
	}
	return e, nil
}

// startOf is when a replay's clock starts: the recording's time, or a
// minute before its first instance became ready.
func startOf(s *snapshot.Snapshot, at time.Time) time.Time {
	start := at
	for _, in := range s.Instances {
		if r, err := time.Parse(time.RFC3339, in.ReadySince); err == nil && !r.After(start) {
			start = r.Add(-time.Minute)
		}
	}
	return start
}

// fileBytes is a profile's model file size: its needs_mib, which is all
// weights by SplitProjector's rule (so a load's projection passes the
// scheduler's check of buffers against the file), else 1 GiB.
func fileBytes(p *core.Profile) int64 {
	if p.NeedsMiB > 0 {
		return int64(p.NeedsMiB) << 20
	}
	return 1 << 30
}

// Close ends the held runs and stops the scheduler.
func (e *Env) Close() {
	for _, l := range e.leases {
		l.Release()
	}
	e.stop()
}

// waitView waits until the scheduler's status shows every node, fresh.
func (e *Env) waitView(n int) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, err := e.Sched.Status(context.Background())
		if err == nil && !st.View.Stale && len(st.View.Nodes) == n {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("replay: the scheduler never showed the snapshot's nodes")
}

// Plan is the API's POST /api/plan answer for profile, decoded. A plan
// check never runs llama-fit-params: a placement not projected yet is
// "placed before llama.cpp's projection", as on the live scheduler.
func (e *Env) Plan(profile string) (map[string]any, error) {
	b, _ := json.Marshal(map[string]string{"model": profile})
	return e.call("POST", "/api/plan", string(b))
}

// Status is the API's GET /api/status answer, decoded.
func (e *Env) Status() (map[string]any, error) { return e.call("GET", "/api/status", "") }

func (e *Env) call(method, path, body string) (map[string]any, error) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.API.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return nil, fmt.Errorf("%s %s: %d %.300s", method, path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// NeedsOf is the base need of every recorded plan: need_mib, measured or
// an estimate whose margin is what required_mib adds.
func NeedsOf(s *snapshot.Snapshot) (map[string]placer.Need, error) {
	out := map[string]placer.Need{}
	for name, raw := range s.Plans {
		var p struct {
			NeedMiB     int  `json:"need_mib"`
			Measured    bool `json:"measured"`
			RequiredMiB int  `json:"required_mib"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("plan %s: %w", name, err)
		}
		if p.Measured || p.NeedMiB == 0 {
			out[name] = placer.Measured(p.NeedMiB)
			continue
		}
		permille := 0
		if p.RequiredMiB > p.NeedMiB {
			permille = (p.RequiredMiB - p.NeedMiB) * 1000 / p.NeedMiB
		}
		out[name] = placer.EstimatedMargin(p.NeedMiB, permille)
	}
	return out, nil
}

// ---- the replayed machines ----

// view is a fleet view of the snapshot's nodes, always fresh. Its figures
// change only while a busy fleet's instances are rebuilt (set).
type view struct {
	mu       sync.Mutex
	nodes    []core.Node
	recorded []core.Node
	changed  chan struct{}
	// gen counts set calls; read is the gen the scheduler last read.
	gen, read int
}

func newView(ns []snapshot.Node, at time.Time) *view {
	v := &view{changed: make(chan struct{}, 1)}
	defer func() { v.recorded = append([]core.Node(nil), v.nodes...) }()
	for _, n := range ns {
		cn := core.Node{ID: core.NodeID(n.ID), Hostname: n.Hostname, Addr: n.Addr, Local: n.Local, Online: n.Online,
			Priority: n.Priority, TotalMiB: n.TotalMiB, FreeMiB: n.FreeMiB, HeadroomMiB: n.HeadroomMiB,
			SharedMemory: n.SharedMemory, LinkMBs: n.LinkMBs, Settle: time.Duration(n.SettleMS) * time.Millisecond, FigureAt: at}
		if n.FreeAvgMiB != nil {
			cn.FreeAvgMiB, cn.FreeAvgKnown = *n.FreeAvgMiB, true
		}
		v.nodes = append(v.nodes, cn)
	}
	v.changed <- struct{}{}
	return v
}

// set gives every node its recorded figures plus extra MiB free (nil:
// the recorded figures) and says the view changed; it returns the free
// figures it set.
func (v *view) set(extra map[core.NodeID]int) map[core.NodeID]int {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.gen++
	free := map[core.NodeID]int{}
	v.nodes = append([]core.Node(nil), v.recorded...)
	for i := range v.nodes {
		n := &v.nodes[i]
		n.FreeMiB = min(max(n.FreeMiB+extra[n.ID], 0), n.TotalMiB)
		if n.FreeAvgKnown {
			n.FreeAvgMiB = min(max(n.FreeAvgMiB+extra[n.ID], 0), n.TotalMiB)
		}
		free[n.ID] = n.FreeMiB
	}
	select {
	case v.changed <- struct{}{}:
	default:
	}
	return free
}

// seen: the scheduler has read the view since the last set.
func (v *view) seen() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.read == v.gen
}

func (v *view) Nodes() []core.Node {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.read = v.gen
	return append([]core.Node(nil), v.nodes...)
}

// nodesNow is the nodes, for a lookup that is not the scheduler's read of
// the view.
func (v *view) nodesNow() []core.Node {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]core.Node(nil), v.nodes...)
}

func (v *view) Age() time.Duration       { return 0 }
func (v *view) Connected() bool          { return true }
func (v *view) LastReconnect() time.Time { return time.Time{} }
func (v *view) Changed() <-chan struct{} { return v.changed }
func (v *view) FetchNode(_ context.Context, id core.NodeID) (core.Node, error) {
	for _, n := range v.nodesNow() {
		if n.ID == id {
			return n, nil
		}
	}
	return core.Node{}, fmt.Errorf("replay: no node %s", id)
}

// EngineFacts gives every node but the scheduler's machine an agent that
// takes generic launches, so a script profile sees the snapshot's nodes
// (scheduler.EngineFactsView; only script plans read it). Agent facts are
// not recorded yet (the snapshot's missing list), so these are generic.
func (v *view) EngineFacts(id core.NodeID) (scheduler.EngineNodeFacts, bool) {
	for _, n := range v.nodesNow() {
		if n.ID == id && !n.Local {
			return scheduler.EngineNodeFacts{Name: n.Hostname, Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}}, true
		}
	}
	return scheduler.EngineNodeFacts{}, false
}

// Resolve: an id, else the host name of exactly one node (the pool's rule).
func (v *view) Resolve(name string) (core.NodeID, error) {
	var found []core.NodeID
	for _, n := range v.nodesNow() {
		if string(n.ID) == name {
			return n.ID, nil
		}
		if strings.EqualFold(n.Hostname, name) {
			found = append(found, n.ID)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", fmt.Errorf("replay: %q names %d nodes", name, len(found))
}
