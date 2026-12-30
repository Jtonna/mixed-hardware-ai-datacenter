package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// ---- the off-loop part: keys, the cache, plans never start ----

// asyncScheduler is a bare Scheduler for ProbeAsync: the probe host of
// probeStore (tool probetool, program "serve" for linux-x86_64), no loop.
func asyncScheduler(t *testing.T) (*Scheduler, *probeHost) {
	t.Helper()
	_, ph := probeStore(t, nil, nil)
	s := &Scheduler{probes: ph, async: newAsyncProbes(), events: make(chan event, 16), loopDone: make(chan struct{}), bgCtx: context.Background()}
	s.opts.Clock = RealClock{}
	cfg := &config.Config{}
	s.cfg.Store(cfg)
	return s, ph
}

func helperReq(node string) script.ProbeRequest {
	return script.ProbeRequest{Engine: "toy", Build: "p1", Tool: probeToolName(), Args: []string{"echo", "--rpc", "{addr:w}"},
		Helpers: []script.Role{{Name: "w", Node: node, Engine: "toy", Build: "p1", Runtime: "program", Program: "serve", Args: []string{"-p", "{port}"}, Env: map[string]string{}}}}
}

func factsA() []script.NodeFacts {
	return []script.NodeFacts{{ID: "a", Platform: "linux-x86_64", TotalDeviceMiB: 15000, Devices: []script.Device{{Kind: "cuda", Name: "GPU0", TotalMiB: 15000, FreeMiB: 9000}}}}
}

func takeWanted(t *testing.T, s *Scheduler) (evHelperWanted, bool) {
	t.Helper()
	select {
	case ev := <-s.events:
		w, ok := ev.(evHelperWanted)
		if !ok {
			t.Fatalf("event %T", ev)
		}
		return w, true
	default:
		return evHelperWanted{}, false
	}
}

// A plan's run never starts helpers; a request's run asks the core once,
// and while it runs every run answers pending; the cached answer is the
// answer from then on.
func TestProbeAsync_PlanNeverStartsHelpersARequestAsksOnce(t *testing.T) {
	s, _ := asyncScheduler(t)
	ctx := withProbeScope(context.Background(), "src")
	plan := runHost{s: s, nodes: factsA(), profile: "p"}
	out, pending, err := plan.ProbeAsync(ctx, helperReq("a"))
	if err != nil || out != nil || !strings.Contains(pending, "a plan never starts them") {
		t.Fatalf("plan run: %q %q %v", out, pending, err)
	}
	if _, ok := takeWanted(t, s); ok {
		t.Fatal("a plan's run asked for helpers")
	}
	reqRun := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	if _, pending, err = reqRun.ProbeAsync(ctx, helperReq("a")); err != nil || pending != "starting its helpers" {
		t.Fatalf("request run: %q %v", pending, err)
	}
	w, ok := takeWanted(t, s)
	if !ok || w.profile != "p" || !slices.Equal(w.nodes, []core.NodeID{"a"}) || w.key == "" || w.scope != "p/"+probeScope(ctx) {
		t.Fatalf("wanted %+v", w)
	}
	if _, pending, _ = reqRun.ProbeAsync(ctx, helperReq("a")); pending != "its helpers run now" {
		t.Fatalf("second run: %q", pending)
	}
	if _, ok := takeWanted(t, s); ok {
		t.Fatal("asked twice for one key")
	}
	s.async.put(w.key, []byte(`{"ok":1}`))
	s.async.end(w.key)
	for _, h := range []runHost{plan, reqRun} {
		if out, pending, err = h.ProbeAsync(ctx, helperReq("a")); string(out) != `{"ok":1}` || pending != "" || err != nil {
			t.Fatalf("cached: %q %q %v", out, pending, err)
		}
	}
	if _, ok := takeWanted(t, s); ok || s.async.isRunning(w.key) {
		t.Fatal("a cached answer started helpers") // when-parity: cached, no helper started
	}
}

// A refusal of the core is answered as pending, with its reason, until it
// is held no more; then the next request's run asks again.
func TestProbeAsync_RefusalIsHeldThenAskedAgain(t *testing.T) {
	s, _ := asyncScheduler(t)
	ctx := context.Background()
	h := runHost{s: s, nodes: factsA(), mayStart: true}
	h.ProbeAsync(ctx, helperReq("a"))
	w, _ := takeWanted(t, s)
	s.async.hold(w.key, "node a is not free", time.Now().Add(time.Hour))
	if _, pending, _ := h.ProbeAsync(ctx, helperReq("a")); pending != "node a is not free" {
		t.Fatalf("held: %q", pending)
	}
	s.async.hold(w.key, "node a is not free", time.Now().Add(-time.Second))
	if _, pending, _ := h.ProbeAsync(ctx, helperReq("a")); pending != "starting its helpers (not started before: node a is not free)" {
		t.Fatalf("after the hold: %q", pending)
	}
}

// A helper node the run's facts do not list (paused, excluded, settling,
// not reporting) is pending, not an error; an unknown program is an error.
func TestProbeAsync_UnusableNodePendingUnknownProgramFails(t *testing.T) {
	s, _ := asyncScheduler(t)
	h := runHost{s: s, nodes: factsA(), mayStart: true}
	if _, pending, err := h.ProbeAsync(context.Background(), helperReq("gone")); err != nil || !strings.Contains(pending, "takes no new load now") {
		t.Fatalf("%q %v", pending, err)
	}
	r := helperReq("a")
	r.Helpers[0].Program = "nope"
	if _, _, err := h.ProbeAsync(context.Background(), r); err == nil || !strings.Contains(err.Error(), "has no program nope") {
		t.Fatalf("%v", err)
	}
	r = helperReq("a")
	r.Tool = "nope"
	if _, _, err := h.ProbeAsync(context.Background(), r); err == nil || !strings.Contains(err.Error(), "is not listed") {
		t.Fatalf("%v", err)
	}
}

// The key: the same facts on another node id give the same key; other
// device facts, another model file under the same name, other args, the
// memory cap or the helper's program args give another.
func TestProbeAsync_KeyStaleness(t *testing.T) {
	_, ph := probeStore(t, nil, nil)
	key := func(req script.ProbeRequest, facts []script.NodeFacts) string {
		t.Helper()
		m := map[string]script.NodeFacts{}
		for _, f := range facts {
			m[f.ID] = f
		}
		k, _, err := ph.asyncKey(req, m)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	base := key(helperReq("a"), factsA())
	b := factsA()
	b[0].ID, b[0].Name = "b", "other"
	b[0].Devices[0].FreeMiB = 1 // free figures are not facts
	if key(helperReq("b"), b) != base {
		t.Error("the same facts on another node give another key")
	}
	c := factsA()
	c[0].Devices[0].TotalMiB = 8000
	if key(helperReq("a"), c) == base {
		t.Error("other device facts give the same key")
	}
	r := helperReq("a")
	r.MemoryMiB = 3000
	if key(r, factsA()) == base {
		t.Error("another memory cap gives the same key")
	}
	r = helperReq("a")
	r.Helpers[0].Args = []string{"-p", "{port}", "-c"}
	if key(r, factsA()) == base {
		t.Error("other helper args give the same key")
	}
	// a model file replaced under the same name
	r = helperReq("a")
	r.Args = append(r.Args, "-m", "{file:w.bin}")
	k1 := key(r, factsA())
	p, _ := ph.deps.FilePath("w.bin")
	later := time.Now().Add(time.Hour)
	os.WriteFile(p, []byte("other weights!"), 0o644)
	os.Chtimes(p, later, later)
	if key(r, factsA()) == k1 {
		t.Error("a replaced model file gives the same key")
	}
}

// ---- the core: which nodes, how often ----

func helperWantedOn(key, scope string, nodes ...core.NodeID) evHelperWanted {
	req := script.ProbeRequest{Engine: "fake", Build: "b1", Tool: "fit"}
	for i, n := range nodes {
		req.Helpers = append(req.Helpers, script.Role{Name: "w" + string(rune('0'+i)), Node: string(n), Engine: "fake", Build: "b1", Runtime: "program", Program: "serve"})
	}
	return evHelperWanted{key: key, scope: scope, profile: "asker", req: req, nodes: nodes}
}

func (h *harness) lastHeld() string {
	h.t.Helper()
	if len(h.helperHeld) == 0 {
		h.t.Fatalf("no helper job held; runs %d", len(h.helperRuns))
	}
	return h.helperHeld[len(h.helperHeld)-1].why
}

// An admitted job holds its free nodes (not free, no load there), sends
// generic launches with no expect figures and no files, and its end
// releases them as after a pass and runs the waiting scripts again.
func TestHelpers_AdmittedOnFreeNodesNothingLoaded(t *testing.T) {
	h, _ := scriptHarness(t)
	h.step(helperWantedOn("k1", "s1", "a", "d"))
	if len(h.helperRuns) != 1 {
		t.Fatalf("runs %d held %v", len(h.helperRuns), h.helperHeld)
	}
	ef := h.helperRuns[0]
	for _, wt := range ef.spec.Workers {
		g := wt.Generic
		if g == nil || g.ExpectMiB != 0 || g.ExpectRAMMiB != 0 || g.Files == nil || len(g.Files) != 0 || len(g.APIKey) < 16 || wt.MinMemAvailableMiB <= 0 {
			t.Fatalf("target %+v %+v", wt, g)
		}
	}
	if h.c.isFree("a") || h.c.isFree("d") {
		t.Fatal("a helper node is free while its job runs")
	}
	if why := h.c.notFreeWhy("a"); why != "a probe's helpers run there" {
		t.Fatalf("not free: %q", why)
	}
	// another load waits for the node
	h.scripted("s", scriptOn("a", "chat", 2000, 0, "on_demand"))
	h.request("s")
	if len(h.generics) != 0 {
		t.Fatal("a load started on a helper node")
	}
	// a second job waits for the first
	h.step(helperWantedOn("k2", "s2", "a"))
	if why := h.lastHeld(); !strings.Contains(why, "one at a time") {
		t.Fatalf("second job: %q", why)
	}
	h.step(evHelperProbed{job: ef.job})
	if h.c.nodes["a"].projecting != 0 || len(h.c.proj.passes) != 0 {
		t.Fatal("the job's nodes were not released")
	}
	if !h.c.passReleased("a") {
		t.Fatal("not released as after a pass (the next load waits for settled figures)")
	}
	if ev := h.histTypes(history.TProbeHelpers); len(ev) != 2 || ev[0].Data["state"] != "started" || ev[1].Data["state"] != "done" {
		t.Fatalf("history %+v", ev)
	}
}

// Never on a node that is held, paused, unplaced, without generic launches,
// cooling down after a helper failure, or planned for another waiting
// script; never on the scheduler's machine.
func TestHelpers_NeverOnABusyPausedOrIncapableNode(t *testing.T) {
	t.Run("held", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", scriptOn("a", "chat", 2000, 0, "on_demand"))
		w := h.request("s")
		h.healthy("s")
		h.granted(w)
		h.step(helperWantedOn("k", "s1", "a"))
		if why := h.lastHeld(); !strings.Contains(why, "not free (held by s)") || !strings.Contains(why, "never evicts") {
			t.Fatalf("%q", why)
		}
		if len(h.helperRuns) != 0 {
			t.Fatal("ran on a held node")
		}
	})
	t.Run("paused", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.view.modify("a", func(n *core.Node) { n.Paused = true })
		h.viewChanged()
		h.step(helperWantedOn("k", "s1", "a"))
		if why := h.lastHeld(); !strings.Contains(why, "not free") {
			t.Fatalf("%q", why)
		}
	})
	t.Run("no generic launch", func(t *testing.T) {
		h, sv := scriptHarness(t)
		f := sv.facts["a"]
		f.Capabilities = nil
		sv.facts["a"] = f
		h.step(helperWantedOn("k", "s1", "a"))
		if why := h.lastHeld(); !strings.Contains(why, "does not take generic launches") {
			t.Fatalf("%q", why)
		}
	})
	t.Run("cooling down", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.step(helperWantedOn("k", "s1", "a"))
		h.step(evHelperProbed{job: h.helperRuns[0].job, err: errors.New("helper on a: refused"), failedNodes: []core.NodeID{"a"}})
		h.clk.Advance(time.Minute)
		h.step(evViewChanged{})
		h.step(helperWantedOn("k", "s1", "a"))
		if why := h.lastHeld(); !strings.Contains(why, "had a helper fail") {
			t.Fatalf("%q", why)
		}
	})
	t.Run("planned for another", func(t *testing.T) {
		h, _ := scriptHarness(t)
		// s holds a and keeps it; other wants a and d, so it waits with its plan
		h.scripted("s", scriptOn("a", "chat", 2000, 0, "always"))
		w := h.request("s")
		h.healthy("s")
		h.granted(w)
		h.scripted("other", hostAndWorker(1000, 1000, 0))
		h.request("other")
		if e := h.c.entries["other"]; e == nil || e.script == nil || e.script.plan == nil {
			t.Fatal("other does not wait with its plan")
		}
		h.step(helperWantedOn("k", "s1", "d"))
		if why := h.lastHeld(); !strings.Contains(why, "planned for other") {
			t.Fatalf("%q", why)
		}
	})
	t.Run("fleet membership", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.c.agents = false
		h.step(helperWantedOn("k", "s1", "a"))
		if why := h.lastHeld(); !strings.Contains(why, "agents membership") {
			t.Fatalf("%q", why)
		}
	})
}

// At most helperStartsMax starts per window over the fleet and
// helperScopeMax per asking script.
func TestHelpers_RateBounds(t *testing.T) {
	h, _ := scriptHarness(t)
	run := func(key, scope string) bool {
		n := len(h.helperRuns)
		h.step(helperWantedOn(key, scope, "a"))
		if len(h.helperRuns) == n {
			return false
		}
		h.step(evHelperProbed{job: h.helperRuns[n].job})
		h.passStopSeenOn("a")
		return true
	}
	if !run("k1", "s1") || !run("k2", "s1") {
		t.Fatal("the first two of one script did not run")
	}
	if run("k3", "s1") || !strings.Contains(h.lastHeld(), "for one script") {
		t.Fatalf("a third of one script: %v", h.helperHeld)
	}
	for i, sc := range []string{"s2", "s3", "s4", "s5"} {
		if !run("k"+sc, sc) {
			t.Fatalf("start %d over the fleet refused: %v", i+3, h.lastHeld())
		}
	}
	if run("k7", "s7") || !strings.Contains(h.lastHeld(), "over the fleet") {
		t.Fatalf("a seventh: %v", h.helperHeld)
	}
	h.clk.Advance(helperStartsWindow)
	h.step(evViewChanged{})
	if !run("k8", "s1") {
		t.Fatalf("after the window: %v", h.lastHeld())
	}
}

// passStopSeenOn: the view shows the stop of a pass's launches on ids.
func (h *harness) passStopSeenOn(ids ...core.NodeID) {
	now := h.c.now
	for _, id := range ids {
		h.view.modify(id, func(n *core.Node) { n.FigureAt, n.StopSeenAt, n.FiguresSinceStop = now, now, 2 })
	}
	h.viewChanged()
}

// ---- a pending plan is never launched ----

// A run with a pending probe is never launched, whatever roles it has; the
// entry waits, and an answer runs the script again.
func TestHelpers_PendingPlanNeverLaunched(t *testing.T) {
	h, _ := scriptHarness(t)
	h.holdScripts = true
	h.scripted("s", scriptOn("a", "chat", 2000, 0, "on_demand"))
	h.request("s")
	if len(h.heldScripts) != 1 {
		t.Fatalf("script runs %d", len(h.heldScripts))
	}
	ef := h.heldScripts[0]
	r := runTestRole(t, h)
	h.step(evScriptPlanned{profile: "s", gen: ef.gen, plan: script.Plan{Roles: []script.Role{r}, API: "chat", Health: "/health", Keep: "on_demand", ReadyTimeoutS: 60,
		Pending: []string{"probe fake fit: its helpers run now"}}})
	if len(h.generics) != 0 || len(h.starts) != 0 || len(h.wlaunches) != 0 {
		t.Fatal("a pending plan was launched")
	}
	if e := h.c.entries["s"]; e == nil {
		t.Fatal("the entry went")
	}
	pending := script.Plan{Roles: []script.Role{r}, API: "chat", Pending: []string{"probe fake fit: its helpers run now"}}
	if rep := h.c.scriptDryPlan(h.cfg.Profiles["s"], &pending, nil, time.Millisecond); rep.Action == PlanStart || !strings.Contains(rep.Reason, "waiting for probe fake fit") {
		t.Fatalf("dry plan of a pending run: %s %q", rep.Action, rep.Reason)
	}
	h.step(evAsyncProbed{})
	if len(h.heldScripts) != 2 {
		t.Fatalf("the script did not run again after the answer: %d runs", len(h.heldScripts))
	}
}

func runTestRole(t *testing.T, h *harness) script.Role {
	t.Helper()
	p := h.cfg.Profiles["s"]
	plan, err := runTestScript(h, p)
	if err != nil || plan == nil || len(plan.Roles) != 1 {
		t.Fatalf("%v %+v", err, plan)
	}
	return plan.Roles[0]
}

// ---- the job: launches, the tool against their addresses, the stop ----

type fakeHelperLauncher struct {
	mu      sync.Mutex
	res     WorkerResult
	specs   []WorkerLaunchSpec
	stopped []uint64
}

func (f *fakeHelperLauncher) Launch(_ context.Context, spec WorkerLaunchSpec, _ func(WorkerReport)) WorkerResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = append(f.specs, spec)
	return f.res
}
func (f *fakeHelperLauncher) Stop(iid uint64, _ []core.NodeID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, iid)
}
func (f *fakeHelperLauncher) ForceNode(core.NodeID) {}
func (f *fakeHelperLauncher) LoadDone(uint64)       {}
func (f *fakeHelperLauncher) StopWait(iid uint64) []core.NodeID {
	f.Stop(iid, nil)
	return nil
}

func TestHelpers_JobRunsTheToolAgainstTheHelpersAndStopsThem(t *testing.T) {
	s, _ := asyncScheduler(t)
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	req := helperReq("a")
	g := agentproto.GenericSpec{Engine: "toy", Build: "p1", Runtime: "program", Program: "serve"}
	ef := effHelperRun{job: 7, key: "k", scope: "s", req: req, spec: WorkerLaunchSpec{IID: 7, Workers: []WorkerTarget{{Node: "a", Generic: &g, Role: "w"}}}}
	s.async.begin("k")
	ev := s.runHelperJob(context.Background(), ef)
	if ev.err != nil || ev.job != 7 {
		t.Fatalf("%+v", ev)
	}
	if !slices.Equal(fl.stopped, []uint64{7}) {
		t.Fatalf("stopped %v", fl.stopped)
	}
	out, ok := s.async.get("k")
	if !ok {
		t.Fatal("the answer was not cached")
	}
	var echo probeEcho
	if err := json.Unmarshal(out, &echo); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(echo.Args, []string{"echo", "--rpc", "192.0.2.1:50100"}) {
		t.Fatalf("tool args %q", echo.Args)
	}
	if s.async.isRunning("k") {
		t.Fatal("still running")
	}
	// a refused helper: its node is the cause, and the helpers are stopped
	fl.res = WorkerResult{Node: "a", Reason: "busy", Message: "a launch runs"}
	fl.stopped = nil
	s.async.begin("k2")
	ev = s.runHelperJob(context.Background(), effHelperRun{job: 8, key: "k2", req: req, spec: ef.spec})
	if ev.err == nil || !slices.Equal(ev.failedNodes, []core.NodeID{"a"}) || !slices.Equal(fl.stopped, []uint64{8}) {
		t.Fatalf("%+v stopped %v", ev, fl.stopped)
	}
	if _, ok := s.async.get("k2"); ok {
		t.Fatal("a failure was cached as an answer")
	}
}

// probe(..., memory_mib=) sets the tool's cap at most to the scheduler's
// probe memory cap: it may only lower it.
func TestProbe_MemoryCapAtMostTheCap(t *testing.T) {
	_, ph := probeStore(t, nil, nil)
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 3000); err == nil || !strings.Contains(err.Error(), "above this scheduler's probe memory cap of 2048") {
		t.Fatalf("above the default cap: %v", err)
	}
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 2048); err != nil {
		t.Fatalf("at the cap: %v", err)
	}
	ph.deps.Sandbox.MemoryMiB = 4096 // LLM_SCHEDULER_PROBE_MEMORY_MIB
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 3000); err != nil {
		t.Fatalf("below a raised cap: %v", err)
	}
	if _, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}, 5000); err == nil {
		t.Fatal("above the cap ran")
	}
}

// A helper job is not a projection pass of its profile (review N4): a profile
// edited from a script to a llama kind while its probe's helpers run does not
// report, or wait for, a projection that is not one.
func TestHelpers_JobIsNoProjectionOfTheProfile(t *testing.T) {
	h := loopTight(t)
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"b": {Name: "b", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 13000}}}
	h.c.putProjection(h.keyedRow("loop", loopFits))
	ev := helperWantedOn("k", "s1", "b")
	ev.profile = "loop"
	h.step(ev)
	if len(h.helperRuns) != 1 {
		t.Fatalf("not admitted: %v", h.helperHeld)
	}
	if ps := h.c.passOf("loop"); ps != nil {
		t.Fatalf("the helper job is loop's projection pass: %+v", ps)
	}
	if pp := h.c.planProjection(h.cfg.Profiles["loop"], h.forcedPlacement("loop"), nil); pp == nil || pp.State != ProjectionUsed {
		t.Fatalf("the plan's projection: %+v", pp)
	}
	if got := h.c.projectNow("loop"); got == ProjectRunning {
		t.Fatal("a projection is said to run")
	}
}
