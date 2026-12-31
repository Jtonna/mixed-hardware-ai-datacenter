package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fleet"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Tests that stay on built-in profiles because their rule cannot be said on
// a script profile (each says why). This whole file goes with the built-in
// planner; nothing outside it uses it.

// ---- from agents_test.go ----

// Left: a script's load shows no upload per worker.
func TestAgents_PerWorkerProgressFromTheAgent(t *testing.T) {
	h := agentsHarness(t)
	h.request("m")
	h.launched(readyIDs())
	in := h.inst("m")
	total, loaded, frac := int64(4<<30), int64(1<<30), 0.25
	h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "a", Addr: "192.0.2.2:50052",
		Load: &agentproto.LoadProgress{Fraction: &frac, BytesTotal: &total, BytesLoaded: &loaded, State: agentproto.LoadReceiving}}})
	ws := h.c.loadWorkers(in, false)
	var got *LoadWorker
	for i := range ws {
		if ws[i].Addr == "192.0.2.2:50052" {
			got = &ws[i]
		}
	}
	if got == nil || got.State != WorkerReceiving || got.BytesSent == nil || *got.BytesSent != loaded || got.BytesTotal != total {
		t.Fatalf("workers %+v", ws)
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// A closed load gate refuses the request in the queue (loadgate.go), before
// any launch: 503 same-build rule with the gate's text (it was a 502
// failed load from startInstance, which also backed the profile off).
func TestAgents_LoadGateRefusesTheLoad(t *testing.T) {
	h := agentsHarness(t)
	h.c.loadGate = func() error { return errors.New("the host program is build abc1234, the release needs a01665d30") }
	w := h.request("m")
	e := h.failed(w, 503, ReasonSameBuild)
	if !strings.Contains(e.Message, "a01665d30") || len(h.wlaunches) != 0 {
		t.Fatalf("%q %d", e.Message, len(h.wlaunches))
	}
}

// Left: the variable is the built-in launch's; a script writes its own environment.
//
// F. The host child of a load with agent workers is told how its workers get
// the model: LLAMA_RPC_FILE_LOAD=required with worker_model_dir, =0 without.
func TestAgents_HostChildGetsRPCFileLoadFromWorkerModelDir(t *testing.T) {
	for _, tc := range []struct {
		modelDir bool
		want     string
	}{{true, "LLAMA_RPC_FILE_LOAD=required"}, {false, "LLAMA_RPC_FILE_LOAD=0"}} {
		h := agentsHarness(t)
		h.autoStart = false
		h.cfg.Defaults.WorkerModelDir = tc.modelDir
		h.request("m")
		h.launched(readyIDs())
		if len(h.starts) != 1 {
			t.Fatalf("starts %d", len(h.starts))
		}
		n := 0
		for _, kv := range h.starts[0].spec.Env {
			if strings.HasPrefix(kv, "LLAMA_RPC_FILE_LOAD=") {
				n++
				if kv != tc.want {
					t.Fatalf("worker_model_dir %v: %q, want %q", tc.modelDir, kv, tc.want)
				}
			}
		}
		if n != 1 {
			t.Fatalf("worker_model_dir %v: env %v", tc.modelDir, h.starts[0].spec.Env)
		}
	}
	// Fleet membership (no agent workers): left as inherited.
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.autoStart = false
	h.llama("m", 8000)
	h.request("m")
	for _, s := range h.starts {
		for _, kv := range s.spec.Env {
			if strings.HasPrefix(kv, "LLAMA_RPC_FILE_LOAD=") {
				t.Fatalf("set without agent workers: %v", s.spec.Env)
			}
		}
	}
}

// ---- from evictheld_plan_test.go ----

// ---- from leasenodes_test.go ----

// Left: a script says which role serves; a scheduler machine that hosts by default is the built-in planner's.
//
// Without a host node the scheduler's machine hosts: the local node, when it
// is placed, is the host and every other node a helper.
func TestLease_LocalNodeHostsWithoutAHostNode(t *testing.T) {
	h := newHarness(t).nodes(hostNode(7000), laptop("l", 7000))
	h.llama("m", 12000, func(p *core.Profile) { p.ForceNodes = []string{"host-1", "l"} })
	g := h.ready("m")
	if len(g.Nodes) != 2 {
		t.Fatalf("nodes %+v", g.Nodes)
	}
	for _, n := range g.Nodes {
		want := RoleHelper
		if n.ID == "host-1" {
			want = RoleHost
		}
		if n.Role != want {
			t.Fatalf("nodes %+v", g.Nodes)
		}
	}
}

// Left: the shares are the built-in split; a script's lease counts the serving node as the whole model (host first: TestLease_ScriptHostFirst).
//
// The three shapes of an instance's machines, host first, the same in the
// lease (the request log's row) and in the status: (1) hosted on the
// scheduler's machine with console helpers: in the lease the scheduler's
// machine is the host with no share (it holds no layers), then the helpers
// with theirs; the status lists only the placed helpers;
// (2) a console that hosts alone: the whole model; (3) a console host
// with helpers: the host first, every share from the split.
func TestLease_HostFirstWithSharesInTheThreeShapes(t *testing.T) {
	type want struct {
		id    core.NodeID
		role  string
		share float64
	}
	// The status lists placed machines only: an unplaced server host is in
	// the lease, not in the status.
	check := func(name string, got []LeaseNode, st []PlacedNodeStatus, w []want) {
		t.Helper()
		skip := 0
		if len(w) > 0 && w[0].share == 0 && w[0].role == RoleHost {
			skip = 1
		}
		if len(got) != len(w) || len(st) != len(w)-skip {
			t.Fatalf("%s: lease %+v status %+v", name, got, st)
		}
		sum := 0.0
		for _, g := range got {
			sum += g.Share
		}
		if math.Abs(sum-1) > 1e-9 {
			t.Fatalf("%s: shares add up to %v", name, sum)
		}
		for i := range w {
			g := got[i]
			placed := i >= skip
			var s PlacedNodeStatus
			if placed {
				s = st[i-skip]
			}
			if core.NodeID(g.ID) != w[i].id || g.Role != w[i].role || g.Share != w[i].share || g.Name == "" {
				t.Fatalf("%s: lease node %d %+v, want %+v", name, i, g, w[i])
			}
			if !placed {
				continue
			}
			if s.ID != w[i].id || s.Role != w[i].role || s.Share != w[i].share {
				t.Fatalf("%s: status node %d %+v, want %+v", name, i, s, w[i])
			}
		}
	}

	// (1) The scheduler's machine hosts; two consoles hold the layers.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 16000, func(p *core.Profile) { p.ForceNodes, p.TensorSplit = []string{"a", "b"}, []int{60, 40} })
	g := h.ready("m")
	check("server host", g.Nodes, instOf(t, h.c.statusDoc(), "m").Nodes,
		[]want{{"host-1", RoleHost, 0}, {"a", RoleHelper, .6}, {"b", RoleHelper, .4}})

	// (1b) The scheduler's machine hosts; one console holds every layer.
	h = newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	g = h.ready("m")
	check("server host, one helper", g.Nodes, instOf(t, h.c.statusDoc(), "m").Nodes,
		[]want{{"host-1", RoleHost, 0}, {"a", RoleHelper, 1}})

	// (2) A console hosts alone.
	h = hostHarnessWith(t, []string{"a"}, nil)
	w := h.request("m")
	h.workersUpAll()
	h.healthy("m")
	g = h.granted(w)
	check("console alone", g.Nodes, instOf(t, h.c.statusDoc(), "m").Nodes, []want{{"a", RoleHost, 1}})
	h.release(g)

	// (3) A console hosts, two more help.
	h = hostHarnessWith(t, []string{"a", "b", "c"}, []int{50, 30, 20})
	w = h.request("m")
	h.workersUpAll()
	h.healthy("m")
	g = h.granted(w)
	check("console host and helpers", g.Nodes, instOf(t, h.c.statusDoc(), "m").Nodes,
		[]want{{"a", RoleHost, .5}, {"b", RoleHelper, .3}, {"c", RoleHelper, .2}})
	h.release(g)
}

// ---- from loadgate_refusal_test.go ----

// Left: the load gate does not apply to scripts (loadgate.go).
//
// Issue #57: with llama.cpp's projection in use, a closed gate made
// projectionWanted skip the pass and projectionRefused never refused, so
// the request waited the whole queue_timeout and its 503 said "a placement
// is available". It is refused at once now, with the gate's reason, and no
// pass or launch runs.
func TestLoadGate_ProjectionRequestRefusedAtOnce(t *testing.T) {
	h := loopTight(t)
	closeGate(h)
	w := h.request("loop")
	wantGateRefusal(t, h, w, "loop")
	if len(h.projects) != 0 || len(h.wlaunches) != 0 {
		t.Fatalf("passes %d launches %d", len(h.projects), len(h.wlaunches))
	}
	// /api/plan and the why output say the same, not "a placement is available"
	if rep := h.c.dryPlan("loop"); rep.Action != PlanReject || !strings.Contains(rep.Reason, gateText) {
		t.Fatalf("plan %+v", rep)
	}
	if r, why := h.c.waitWhy(h.cfg.Profiles["loop"]); r != ReasonSameBuild || !strings.Contains(why, gateText) {
		t.Fatalf("why %q %q", r, why)
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// Without the projection the gate refused in startInstance, as a failed
// load (502) that backed the profile off, so the next request got
// "backed off" instead of the reason. Both requests now get the gate's
// refusal, and the profile is not backed off.
func TestLoadGate_RefusalIsNotAFailedLoad(t *testing.T) {
	h := agentsHarness(t)
	closeGate(h)
	wantGateRefusal(t, h, h.request("m"), "m")
	if _, on := h.c.backoffActive("m"); on {
		t.Fatal("the profile was backed off")
	}
	wantGateRefusal(t, h, h.request("m"), "m")
	if len(h.wlaunches) != 0 {
		t.Fatalf("%d launches", len(h.wlaunches))
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// Point 1: a node that is merely not ready yet is not the gate. With the
// gate open, a request for a node held after its agent's restart waits,
// the gate is never named as the reason, and the request loads when the
// node is ready. (With the gate closed: TestLoadGate_ClosedGateWinsOverANodeNotReady.)
func TestLoadGate_ANodeNotReadyStillWaits(t *testing.T) {
	h := agentsHarness(t)
	h.c.loadGate = func() error { return nil }
	h.c.ns("a").agentHold = h.clk.Now().Add(30 * time.Second)
	w := h.request("m")
	h.pending(w)
	if r, _ := h.c.waitWhy(h.cfg.Profiles["m"]); r == ReasonSameBuild {
		t.Fatal("an open gate named as the reason")
	}
	h.advance(31 * time.Second)
	if len(h.wlaunches) != 1 {
		t.Fatalf("%d launches after the hold", len(h.wlaunches))
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// Point 3: a loaded model keeps serving with the gate closed: its requests
// are admitted, and /api/plan says serve.
func TestLoadGate_LoadedModelStillServes(t *testing.T) {
	h := agentsHarness(t)
	h.agentReady("m")
	closeGate(h)
	w := h.request("m")
	h.granted(w)
	if rep := h.c.dryPlan("m"); rep.Action != PlanServe {
		t.Fatalf("plan %+v", rep)
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// The refusal carries the gate's own text for each of its causes (the
// texts of Pool.LoadGate and cmd/llm-scheduler hostBuildCheck) and ends
// cause-neutrally: a restart once the cause is fixed, with /api/system
// naming it. It never tells to change server_bin when that is not the
// cause.
func TestLoadGate_RefusalTextFitsEachCause(t *testing.T) {
	for name, text := range map[string]string{
		"no verified release": "Potluck serves no verified program release: programs/0.1.0: llama-server: sha256 mismatch",
		"build not readable":  "the build of the host program cannot be read, so the same-build rule cannot be checked: exec: \"llama-server\": executable file not found in $PATH",
		"another build":       gateText,
	} {
		t.Run(name, func(t *testing.T) {
			h := agentsHarness(t)
			h.c.loadGate = func() error { return errors.New(text) }
			e := h.failed(h.request("m"), http.StatusServiceUnavailable, ReasonSameBuild)
			if !strings.Contains(e.Message, text) || !strings.Contains(e.Message, "until the scheduler is restarted with that fixed") ||
				!strings.Contains(e.Message, "/api/system") || strings.Contains(e.Message, "server_bin") {
				t.Fatalf("%q", e.Message)
			}
		})
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// NIT-1: a forced profile that names an excluded node gets the same answer
// from the queue and from /api/plan when the gate is closed too: the
// exclusion, which the queue checks first.
func TestLoadGate_ExclusionFirstInQueueAndPlan(t *testing.T) {
	h := agentsHarness(t)
	closeGate(h)
	h.cfg.ExcludeNodes = []string{"b"}
	h.viewChanged()
	e := h.failed(h.request("m"), http.StatusServiceUnavailable, ReasonNodeExcluded)
	rep := h.c.dryPlan("m")
	if rep.Action != PlanReject || rep.Reason != e.Message || rep.ExcludedBy == "" {
		t.Fatalf("plan %+v, queue %q", rep, e.Message)
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// NIT-2: a profile whose instance is still there (draining after an
// unload while a request waits for it) times out with the instance's
// reason, not the gate's: the gate only stops new loads.
func TestLoadGate_WaitWhyWithAnInstanceIsNotTheGate(t *testing.T) {
	h := agentsHarness(t)
	h.agentReady("m")
	closeGate(h)
	if r, why := h.c.waitWhy(h.cfg.Profiles["m"]); r == ReasonSameBuild || strings.Contains(why, gateText) {
		t.Fatalf("why %q %q", r, why)
	}
}

// Left: the load gate does not apply to scripts (loadgate.go).
//
// NIT-3: the gate is static, so with it closed a request is refused at
// once even when its node is merely not ready yet: waiting for the node
// cannot open the gate.
func TestLoadGate_ClosedGateWinsOverANodeNotReady(t *testing.T) {
	h := agentsHarness(t)
	closeGate(h)
	h.c.ns("a").agentHold = h.clk.Now().Add(30 * time.Second)
	wantGateRefusal(t, h, h.request("m"), "m")
}

// ---- from nonodes_test.go ----

// Left: built-in profiles, estimated needs and fleet membership (scripts and commands: TestNoNodeLeft_EveryScriptAndCommandIsPlannedWithoutAPanic).
//
// The 0.1.7 readiness crash: exclude_nodes written, then the tight
// settings, then every profile planned (GET /api/profiles) with no node
// left to place on. CheckCapacity divided by the number of candidate nodes
// in its configured-margin branch. Now every kind of profile is planned and
// requested without a panic, and none starts:
//   - an automatic profile (measured and estimated need), and one whose
//     allow_tiers admit only excluded nodes: refused, capacity 0 or the
//     tiers' exclusion;
//   - a profile forcing an excluded node, and a command profile on the
//     excluded local node: refused by the exclusion;
//   - a profile forcing a node not in the view: never started.
func TestNoNodeLeft_EveryProfileKindIsPlannedWithoutAPanic(t *testing.T) {
	views := map[string]func() []core.Node{
		"only the local node": func() []core.Node { return []core.Node{hostNode(6000)} },
		"local and consoles": func() []core.Node {
			return []core.Node{hostNode(6000), ps5("a", 2, 15000), ps5("b", 4, 15000)}
		},
	}
	for vn, view := range views {
		for _, mode := range []string{"fleet", "agents"} {
			name := vn + "/" + mode
			h := inMode(newHarness(t).nodes(view()...), mode)
			h.llama("auto", 7000)
			h.llama("est", 0)
			h.needs["est"] = NeedInfo{Need: placer.Estimated(7000), FileBytes: 4 << 30}
			h.llama("tier", 7000, func(p *core.Profile) { p.AllowTiers = []int{1} })
			h.llama("fx", 7000, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
			h.llama("fm", 7000, func(p *core.Profile) { p.ForceNodes = []string{"ghost"} })
			h.command("cmd", 2000)
			h.viewChanged()

			nc := cloneCfg(h.c.cfg)
			nc.ExcludeNodes = []string{"host-1", "a", "b"}
			h.step(evConfig{cfg: nc})
			plans := func(stage string) map[string]PlanReport {
				out := map[string]PlanReport{}
				for _, p := range []string{"auto", "est", "tier", "fx", "fm", "cmd"} {
					func() {
						defer func() {
							if r := recover(); r != nil {
								t.Fatalf("%s, %s: planning %s panicked: %v", name, stage, p, r)
							}
						}()
						out[p] = h.c.dryPlan(p)
					}()
				}
				return out
			}
			plans("excluded")
			tight := cloneCfg(h.c.cfg)
			liveTight(&harness{cfg: tight})
			h.step(evConfig{cfg: tight})
			ps := plans("excluded, then tight")
			for _, p := range []string{"auto", "est", "tier", "fm"} {
				t.Logf("%s: %s: %s %q", name, p, ps[p].Action, ps[p].Reason)
			}
			for _, p := range []string{"auto", "est", "tier", "fx", "cmd"} {
				if ps[p].Action != PlanReject {
					t.Errorf("%s: %s plan %s %q, want a refusal", name, p, ps[p].Action, ps[p].Reason)
				}
			}
			for _, p := range []string{"fx", "cmd"} {
				if ps[p].ExcludedBy == "" || !strings.Contains(ps[p].Reason, "excluded by config") {
					t.Errorf("%s: %s refused for %q, not by the exclusion", name, p, ps[p].Reason)
				}
			}
			if a := ps["fm"].Action; a == PlanStart || a == PlanEvict {
				t.Errorf("%s: fm plan %s for a node not in the view", name, a)
			}
			for _, p := range []string{"auto", "est", "tier", "fx", "fm", "cmd"} {
				w := h.request(p)
				if h.c.insts[p] != nil {
					t.Errorf("%s: %s started with every node excluded", name, p)
				}
				if p != "fm" {
					if a, ok := h.peek(w); !ok || a.err == nil {
						t.Errorf("%s: %s not refused at once: %+v %v", name, p, a, ok)
					}
				}
			}
		}
	}
}

// Left: as above; a script's plan report does not fill excluded_by (scripts and commands: TestNoNodeLeft_TheExcludedMachineCases).
//
// The cases on live once both laptops are excluded: the local node (the
// OMEN, by hostname) and the Alienware (by id). Six laptop profiles force
// them alone, together, or with consoles; one profile forces a console that
// is paused; the command profiles (speech, images) run on the excluded local
// node; an automatic profile admits only the laptops' tier. With the
// defaults and the tight settings, fleet and agents, each is listed,
// planned and requested without a panic or an error of its own, is refused
// at once, and nothing starts.
func TestNoNodeLeft_TheLiveLaptopCases(t *testing.T) {
	alien := laptop("02:00:00:00:00:44", 7000)
	alien.Hostname = "alienware"
	nodes := func() []core.Node {
		b := ps5("b", 4, 15000)
		b.Paused = true
		return []core.Node{hostNode(6000), alien, ps5("a", 2, 15000), b, ps5("c", 6, 15000)}
	}
	laptops := map[string][]string{
		"lap-local":          {"host-1"},
		"lap-alien":          {"alienware"},
		"lap-both":           {"host-1", "alienware"},
		"lap-alien-by-id":    {"02:00:00:00:00:44"},
		"lap-local-consoles": {"host-1", "a", "c"},
		"lap-alien-consoles": {"alienware", "a"},
	}
	for _, tight := range []bool{false, true} {
		for _, mode := range []string{"fleet", "agents"} {
			name := fmt.Sprintf("tight %v/%s", tight, mode)
			h := inMode(newHarness(t).nodes(nodes()...), mode)
			for p, force := range laptops {
				h.llama(p, 5000, func(pr *core.Profile) { pr.ForceNodes = force })
			}
			h.llama("on-paused", 5000, func(pr *core.Profile) { pr.ForceNodes = []string{"b"} })
			h.llama("laptop-tier", 5000, func(pr *core.Profile) { pr.AllowTiers = []int{2, 3} })
			h.command("whisper", 5400)
			h.command("images", 6000)
			h.viewChanged()
			nc := cloneCfg(h.c.cfg)
			nc.ExcludeNodes = []string{"host-1", "02:00:00:00:00:44"}
			if tight {
				liveTight(&harness{cfg: nc})
			}
			h.step(evConfig{cfg: nc})

			var all []string
			for p := range h.c.cfg.Profiles {
				all = append(all, p)
			}
			sort.Strings(all)
			for _, p := range all {
				var r PlanReport
				func() {
					defer func() {
						if v := recover(); v != nil {
							t.Fatalf("%s: planning %s panicked: %v", name, p, v)
						}
					}()
					r = h.c.dryPlan(p)
				}()
				if r.Action != PlanReject {
					t.Errorf("%s: %s plan %s %q, want a refusal", name, p, r.Action, r.Reason)
				}
				_, isLaptop := laptops[p]
				if (isLaptop || p == "whisper" || p == "images") && r.ExcludedBy == "" {
					t.Errorf("%s: %s refused for %q, not by the exclusion", name, p, r.Reason)
				}
				if p == "on-paused" && !strings.Contains(r.Reason, "paused by an operator") {
					t.Errorf("%s: on-paused refused for %q", name, r.Reason)
				}
				w := h.request(p)
				a, ok := h.peek(w)
				if !ok || a.err == nil {
					t.Errorf("%s: %s not refused at once", name, p)
				} else if a.err.Status == http.StatusInternalServerError {
					t.Errorf("%s: %s answered with an internal error: %v", name, p, a.err)
				}
				if h.c.insts[p] != nil || h.c.entries[p] != nil {
					t.Errorf("%s: %s started or queued", name, p)
				}
			}
			if _, err := func() (st Status, err error) {
				defer func() {
					if v := recover(); v != nil {
						err = fmt.Errorf("status panicked: %v", v)
					}
				}()
				return h.c.statusDoc(), nil
			}(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
}

// ---- from nooption_test.go ----

// Left: a load on chosen nodes (the pinned copy it guards against) and the compared plan rows are the built-in planner's.
//
// Loads, plans and statuses that do not use a chosen-zones load are as
// before: no pinned copy is made, the instance runs the configured profile
// (the same pointer), the plan is the configured profile's, and the status
// carries none of the new fields. A configured force_nodes profile too.
func TestPin_NoOptionChangesNothing(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 8000)
	h.llama("f", 6000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
	h.autoExit = false
	h.viewChanged()
	for _, name := range []string{"m", "f"} {
		if got, want := h.c.dryPlan(name), h.c.dryPlanOf(name, h.c.cfg.Profiles[name]); !reflect.DeepEqual(got, want) {
			t.Fatalf("plan of %s\n got %+v\nwant %+v", name, got, want)
		}
	}
	h.ready("m")
	h.load("f")
	h.healthy("f")
	h.wantNodes("f", "b")
	if len(h.c.pins) != 0 {
		t.Fatalf("pins %v", h.c.pins)
	}
	for _, name := range []string{"m", "f"} {
		in := h.inst(name)
		if in.prof != h.c.cfg.Profiles[name] {
			t.Fatalf("%s runs a copy of its profile", name)
		}
		st := h.c.instStatus(in)
		if st.PinnedNodes != nil || st.Drain || st.DrainEtaS != nil || st.StaleProfile {
			t.Fatalf("%s status %+v", name, st)
		}
	}
}

// ---- from occupied_test.go ----

// Left: occupied-only cases are counted for built-in and command profiles only, never for a script (the rule on a command profile: TestOccupiedOnly_CommandWaitedForTheOccupantToLeave).
func TestOccupiedOnly_WaitedForTheOccupantToLeave(t *testing.T) {
	for _, forced := range []bool{true, false} {
		h, g := occupiedHarnessBuiltin(t, forced)
		h.release(g)
		w := h.request("m")
		if h.c.insts["m"] != nil {
			t.Fatalf("forced %v: m started while small holds a", forced)
		}
		for range 3 { // many passes, one case
			h.advance(time.Second)
			h.viewChanged()
		}
		if len(occupiedEvents(h)) != 0 {
			t.Fatalf("forced %v: an event before the case ended", forced)
		}
		h.step(evUnload{profile: "small"}) // the occupant leaves by itself
		h.advance(5 * time.Second)
		h.view.modify("a", func(n *core.Node) { n.FreeMiB = 15000 })
		h.viewChanged()
		h.advance(time.Second)
		if h.c.insts["m"] == nil {
			t.Fatalf("forced %v: m did not start after small left", forced)
		}
		e := oneOccupiedBuiltin(t, h, "waited")
		if ws, _ := e.Data["wait_s"].(float64); ws < 3 {
			t.Fatalf("forced %v: wait_s %v", forced, e.Data["wait_s"])
		}
		if _, ok := e.Data["evicted"]; ok {
			t.Fatalf("forced %v: evicted set without an eviction", forced)
		}
		_ = w
	}
}

// Left: occupied-only cases are counted for built-in and command profiles only, never for a script (the rule on a command profile: TestOccupiedOnly_CommandStartedAfterAnEviction).
func TestOccupiedOnly_StartedAfterAnEviction(t *testing.T) {
	h, g := occupiedHarnessBuiltin(t, true)
	h.release(g)
	h.request("m")
	h.advance(31 * time.Second) // small passes min_hold: it is evicted
	h.viewChanged()
	for range 4 {
		h.advance(2 * time.Second)
		h.view.modify("a", func(n *core.Node) { n.FreeMiB = 15000 })
		h.viewChanged()
	}
	if h.c.insts["m"] == nil {
		t.Fatalf("m did not start after the eviction")
	}
	e := oneOccupiedBuiltin(t, h, "evicted")
	ev, _ := e.Data["evicted"].([]map[string]any)
	if len(ev) != 1 || ev[0]["profile"] != "small" || ev[0]["busy"] != false {
		t.Fatalf("evicted %#v", e.Data["evicted"])
	}
	if idle, _ := ev[0]["idle_s"].(float64); idle < 30 {
		t.Fatalf("idle_s %v", ev[0]["idle_s"])
	}
}

// Left: occupied-only cases are counted for built-in and command profiles only, never for a script (the rule on a command profile: TestOccupiedOnly_CommandTimedOut).
func TestOccupiedOnly_TimedOut(t *testing.T) {
	h, _ := occupiedHarnessBuiltin(t, true)
	h.c.cfg.Defaults.QueueTimeout = 20 * time.Second // before small passes min_hold (30 s): nothing evicts it
	w := h.request("m")
	h.advance(21 * time.Second)
	h.viewChanged()
	if a, ok := h.peek(w); !ok || a.err == nil {
		t.Fatalf("m was not refused at queue_timeout")
	}
	e := oneOccupiedBuiltin(t, h, "timed_out")
	if e.Data["how"] != "queue_timeout" {
		t.Fatalf("how %v", e.Data["how"])
	}
	if ws, _ := e.Data["wait_s"].(float64); ws < 20 {
		t.Fatalf("wait_s %v", e.Data["wait_s"])
	}
}

// Left: occupied-only cases are counted for built-in and command profiles only, never for a script (the rule on a command profile: TestOccupiedOnly_CommandCancelled).
func TestOccupiedOnly_Cancelled(t *testing.T) {
	h, _ := occupiedHarnessBuiltin(t, true)
	w := h.request("m")
	h.advance(5 * time.Second)
	h.cancel(w)
	oneOccupiedBuiltin(t, h, "cancelled")
}

// Left: occupied-only cases are counted for built-in and command profiles only, never for a script (the rule on a command profile: TestOccupiedOnly_CommandNotCountedOtherwise).
//
// Not counted: a request that starts at once, and one that waits for a
// reason other than an occupied console.
func TestOccupiedOnly_NotCountedOtherwise(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 9000, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.viewChanged()
	h.release(h.ready("m"))
	if n := len(occupiedEvents(h)); n != 0 {
		t.Fatalf("%d events for a request that started at once", n)
	}
	h = newHarness(t).nodes(ps5("a", 2, 5000))
	h.llama("big", 9000)
	h.viewChanged()
	w := h.request("big") // too big for any node: nothing of ours is in the way
	h.advance(5 * time.Second)
	h.cancel(w)
	if n := len(occupiedEvents(h)); n != 0 {
		t.Fatalf("%d events for a request no occupant was in the way of", n)
	}
}

// ---- from peakcycle_test.go ----

// Left: share, reservation and basis are the built-in plan's figures; a script has none (the peaks: TestPeakCycles_UnloadEventCarriesEveryScriptCyclePeak).
//
// Every cycle's peak goes into its instanceUnloaded event, with what the
// plan reserved on the node and whether the cycle ended normally, with the
// reserve on and off alike: the event keeps the spread the stored peak
// loses (a normal cycle replaces it).
func TestPeakCycles_UnloadEventCarriesEveryCyclePeak(t *testing.T) {
	for _, reserve := range []bool{false, true} {
		h := newHarness(t).nodes(psNode("a", 2, 12400))
		if reserve {
			h.cfg.Defaults.FillReserveKiBPerToken = 8
		}
		p := h.llama("m", 8000, func(p *core.Profile) { p.Ctx = 65536 }) // need 8000 + fill 512
		cycle(h, 9500, true)
		cycle(h, 8900, false)
		cycle(h, 8700, true)
		evs := unloadEvents(h)
		if len(evs) != 3 {
			t.Fatalf("reserve %v: %d unload events", reserve, len(evs))
		}
		for i, want := range []struct {
			peak   int
			normal bool
		}{{9500, true}, {8900, false}, {8700, true}} {
			e := evs[i]
			if e.Data["shape"] != shapeOf(p) || e.Data["ended_normally"] != want.normal {
				t.Fatalf("reserve %v cycle %d: %+v", reserve, i, e.Data)
			}
			ps := cyclePeaksOf(t, e)
			if len(ps) != 1 || ps[0]["node_id"] != "a" || ps[0]["node"] != "a" || ps[0]["peak_mib"] != want.peak || ps[0]["no_peak"] != nil {
				t.Fatalf("reserve %v cycle %d: %+v", reserve, i, ps)
			}
		}
		first := cyclePeaksOf(t, evs[0])[0]
		wantShare, wantReserved := 8000, 8000
		if reserve {
			wantReserved = 8512
		}
		if first["share_mib"] != wantShare || first["reserved_mib"] != wantReserved || first["basis"] != BasisProjected {
			t.Fatalf("reserve %v: plan figures %+v", reserve, first)
		}
		// With the reserve on, the second cycle was planned on the stored
		// peak of the first (peaks are kept only with the reserve on).
		second := cyclePeaksOf(t, evs[1])[0]
		if reserve && (second["reserved_mib"] != 9500 || second["basis"] != BasisPeak) {
			t.Fatalf("second cycle planned %+v, want the stored peak 9500", second)
		}
		if !reserve && second["reserved_mib"] != 8000 {
			t.Fatalf("second cycle planned %+v, want 8000", second)
		}
	}
}

// Left: its half with the reserve on: stored peaks reserve memory for built-in profiles only (the rest: the test of the same name without Builtin).
//
// The flip list: nothing reads the per-cycle figures for placement. The
// same cycles run twice, once with the cycle's peaks recorded and once with
// none (no reading reached the instance); every plan row of every profile
// is identical while the instance is loaded, and with the reserve off (the
// figures are then collected and nothing is stored) after every cycle too.
// With the reserve on a recorded cycle peak becomes the stored peak when the
// cycle ends (reserve.go, unchanged and tested there); the comparison then
// stops at the cycle's end.
func TestPeakCycles_FlipListByEveryRowBuiltin(t *testing.T) {
	type snap struct {
		loaded []map[string]PlanReport // while loaded, each cycle
		after  map[string]PlanReport
		events []history.Event
	}
	run := func(t *testing.T, reserve, record bool) snap {
		h := newHarness(t).nodes(psNode("a", 2, 12400), psNode("b", 4, 12400))
		if reserve {
			reserveOnSettings(h)
		}
		h.llama("m", 8000, func(p *core.Profile) { p.Ctx = 65536; p.ForceNodes = []string{"a"} })
		h.llama("other", 0, func(p *core.Profile) { p.ForceNodes, p.TTL = []string{"a", "b"}, ptrDur(0) })
		h.needs["other"] = NeedInfo{Need: placer.Estimated(6000), FileBytes: 1 << 31, DeviceMiB: 100}
		h.llama("free", 0, func(p *core.Profile) { p.TTL = ptrDur(0) })
		h.needs["free"] = NeedInfo{Need: placer.Estimated(5000), FileBytes: 1 << 31, DeviceMiB: 100}
		h.llama("onb", 3000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
		h.viewChanged()
		plans := func() map[string]PlanReport {
			out := map[string]PlanReport{}
			for name := range h.cfg.Profiles {
				out[name] = h.c.dryPlan(name)
			}
			return out
		}
		var s snap
		for i, gave := range []int{9500, 8900, 8700} {
			h.request("m")
			setLoad(h, "m", rpcDev(addrA, 7000, 700, 300))
			h.healthy("m")
			h.view.modify("a", func(n *core.Node) { n.FreeMiB -= gave })
			h.viewChanged()
			if !record {
				h.inst("m").cyclePeak = nil // as if no reading had reached it
			}
			s.loaded = append(s.loaded, plans())
			if !record {
				// and none reaches it before the cycle ends (taken after
				// the plans: the base also feeds the node's measured use)
				delete(h.inst("m").baseFree, "a")
			}
			if i == 1 {
				in := h.inst("m")
				h.exitChild(in.iid, instance.ExitStatus{Code: 1})
				h.step(evViewChanged{})
			} else {
				h.step(evUnload{profile: "m", force: true})
			}
			h.advance(time.Minute)
			h.view.modify("a", func(n *core.Node) { n.FreeMiB += gave })
			h.viewChanged()
		}
		s.after = plans()
		s.events = unloadEvents(h)
		return s
	}
	for _, reserve := range []bool{false, true} {
		with, without := run(t, reserve, true), run(t, reserve, false)
		if len(with.events) != 3 || len(without.events) != 3 {
			t.Fatalf("reserve %v: events %d and %d", reserve, len(with.events), len(without.events))
		}
		for i := range with.events {
			w, wo := cyclePeaksOf(t, with.events[i])[0], cyclePeaksOf(t, without.events[i])[0]
			if w["peak_mib"] == nil || wo["peak_mib"] != nil {
				t.Fatalf("reserve %v cycle %d: recorded %+v, not recorded %+v", reserve, i, w, wo)
			}
		}
		for i := range without.loaded {
			if reserve && i > 0 {
				break // planned on the stored peak of the cycle before (reserve.go)
			}
			for name, want := range without.loaded[i] {
				if g := with.loaded[i][name]; !reflect.DeepEqual(g, want) {
					t.Errorf("reserve %v cycle %d: %s while loaded differs with cycle peaks recorded:\n%+v\n%+v", reserve, i, name, g, want)
				}
			}
		}
		if reserve {
			continue
		}
		for name, want := range without.after {
			if g := with.after[name]; !reflect.DeepEqual(g, want) {
				t.Errorf("%s after the cycles differs with cycle peaks recorded:\n%+v\n%+v", name, g, want)
			}
		}
	}
}

// ---- from probehelpers_test.go ----

// Left: scripts have no projection pass.
//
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

// ---- from probehelpers_queue_test.go ----

// Left: the built-in twin of TestHelpers_RequestOnlyDelayedByTheJob.
func TestHelpers_BuiltinRequestOnlyDelayedByTheJob(t *testing.T) {
	h := builtinAndHelpers(t)
	h.step(helperWantedOn("k", "s1", "b"))
	if len(h.helperRuns) != 1 {
		t.Fatalf("not admitted: %v", h.helperHeld)
	}
	w := h.request("loop")
	h.pending(w)
	if d := h.c.helperJobMax() - h.cfg.Defaults.WorkerStartTimeout; d != 195*time.Second {
		t.Fatalf("the job's bound is %v beyond worker_start_timeout; docs/script-profiles.md says 195 s", d)
	}
	h.advance(h.c.helperJobMax())
	h.pending(w)
	if len(h.wlaunches) != 0 {
		t.Fatal("a load started on the helper's node")
	}
	h.step(evHelperProbed{job: h.helperRuns[0].job})
	h.pending(w)
	h.passStopSeen()
	if len(h.wlaunches) != 1 {
		t.Fatalf("the request did not load after the job: %d launches", len(h.wlaunches))
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}

// Left: the built-in twin of TestHelpers_NoJobOnANodeAWaitingScriptMayUse.
//
// A request that has waited already could run out of its queue_timeout
// behind a job that starts now, so none starts on a node it may use; the
// load then starts as without the probe.
func TestHelpers_NoJobOnANodeABuiltinRequestWaitsFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*core.Profile)
		held bool
	}{
		{"forced on it", func(*core.Profile) {}, true},
		{"no forced nodes", func(p *core.Profile) { p.ForceNodes, p.TensorSplit = nil, nil }, true},
		{"other tiers only", func(p *core.Profile) { p.ForceNodes, p.TensorSplit, p.AllowTiers = nil, nil, []int{99} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := builtinAndHelpers(t)
			p := *h.cfg.Profiles["loop"]
			tc.mod(&p)
			h.c.entries["loop"] = &entry{prof: &p, waiters: []*waiter{{profile: "loop", reply: make(chan answer, 2)}}}
			why := h.c.helperAdmit(helperWantedOn("k", "s1", "b"))
			if held := strings.Contains(why, "may be used by loop, which waits"); held != tc.held {
				t.Fatalf("held %v (%q), want %v", held, why, tc.held)
			}
		})
	}
	t.Run("the aged request loads", func(t *testing.T) {
		h := builtinAndHelpers(t)
		h.cfg.Defaults.DrainAfter = time.Hour // the model on a is busy: not evicted
		h.scripted("s", scriptOn("a", "chat", 2000, 0, "on_demand"))
		busy := h.request("s")
		h.healthy("s")
		g := h.granted(busy)
		w := h.request("loop")
		h.advance(500 * time.Second)
		h.pending(w)
		h.step(helperWantedOn("k", "s1", "b"))
		if len(h.helperRuns) != 0 {
			t.Fatal("a helper job started on a node the request waits for")
		}
		h.release(g)
		h.advance(150 * time.Second)
		if a, ok := h.peek(w); ok && a.err != nil || len(h.wlaunches) != 1 {
			t.Fatalf("%d launches, answered %v", len(h.wlaunches), a.err)
		}
	})
}

// ---- from readingdevices_spin_test.go ----

// Left: the host launch is the built-in engine's; a script's serving role is a generic launch (TestReadingDevicesGenericRefusalDoesNotSpin).
//
// Host launches the agent refuses reading_devices on every try are tried at
// most once per hold period.
func TestReadingDevicesHostRefusalDoesNotSpin(t *testing.T) {
	h := hostHarness(t)
	h.request("m")
	start, answered, hosts := h.c.now, 0, 0
	for h.c.now.Before(start.Add(spinWindow)) {
		if len(h.wlaunches) > answered {
			answered = len(h.wlaunches)
			hosts++
			h.hostFail = &LaunchRefused{Node: "a", Reason: agentproto.ReasonReadingDevices, Message: "the agent is restarting for an update; try again in a moment",
				Text: "the agent of a refused the host launch: reading_devices: the agent is restarting for an update; try again in a moment"}
			h.workersUp()
			if h.hostFail != nil {
				t.Fatal("the host was not started after its workers came up")
			}
		}
		h.advance(time.Millisecond)
	}
	passesPerHold(t, "host launches", hosts)
}

// ---- from rules_cacheroom_test.go ----

// Left: a script's plan carries no reload-from-cache figures.
//
// The plan carries the figures for a node that reports its cache, and none for
// one that does not; the verdict is the same either way.
func TestReloadPlanCacheOccupied(t *testing.T) {
	for _, tc := range []struct {
		name     string
		known    bool
		cached   int
		occupied bool
	}{
		{"occupied", true, 6959, true},
		{"not occupied", true, 1184, false},
		{"no cache figure", false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := reloadConsole(t, true, 2.7, 2.9)
			h.view.modify("a", func(n *core.Node) { n.CachedMiB, n.CachedKnown = tc.cached, tc.known })
			h.viewChanged()
			r := h.c.dryPlan("m").ReloadFromCache[0]
			if r.Verdict != ReloadFull || r.CacheOccupied != tc.occupied {
				t.Fatalf("reload %+v", r)
			}
			if !tc.known {
				if r.CachedNowMiB != nil || r.CacheRoomMiB != nil {
					t.Fatalf("figures without a cache figure: %+v", r)
				}
				return
			}
			want := r.MemoryMiB - r.MarginMiB - r.ModelMiB - tc.cached
			if r.CachedNowMiB == nil || *r.CachedNowMiB != tc.cached || r.CacheRoomMiB == nil || *r.CacheRoomMiB != want {
				t.Fatalf("reload %+v", r)
			}
		})
	}
}

// Left: a script's plan carries no reload-from-cache figures (the record: TestLastLoad_KeptPerNode).
//
// The scheduler keeps, per node, the model file of the last load that became
// ready there; the plan uses it.
func TestReloadPlanCacheLastFile(t *testing.T) {
	h := reloadConsole(t, true, 2.7, 2.9)
	h.llama("other", 3000)
	h.view.modify("a", func(n *core.Node) { n.CachedMiB, n.CachedKnown = 6959, true })
	h.viewChanged()
	plan := func() NodeReload { h.t.Helper(); return h.c.dryPlan("m").ReloadFromCache[0] }
	load := func(profile string) {
		h.t.Helper()
		w := h.request(profile)
		h.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"a": "l-" + profile}})
		h.healthy(profile)
		h.release(h.granted(w))
		if err := h.c.unload(profile, false); err != nil {
			t.Fatal(err)
		}
		h.step(evTick{})
		h.wantState(profile, "absent")
		h.advance(4 * time.Second) // settle
	}

	// Unknown: nothing loaded since the scheduler started.
	if r := plan(); !r.CacheOccupied || r.CacheLastFile != "" || r.CacheNote != CacheNoteUnknown {
		t.Fatalf("unknown: %+v", r)
	}
	// Another model was the last ready load: flagged, named.
	load("other")
	if r := plan(); !r.CacheOccupied || r.CacheLastFile != "other.gguf" || r.CacheNote != "last load on this node was other.gguf" {
		t.Fatalf("other: %+v", r)
	}
	// This model was: not flagged, the numbers stay.
	load("m")
	if r := plan(); r.CacheOccupied || r.CacheLastFile != "m.gguf" || r.CacheNote != CacheNoteSameFile || r.CacheRoomMiB == nil || *r.CacheRoomMiB >= r.FileMiB {
		t.Fatalf("same: %+v", r)
	}
}

// ---- from rules_exclude_test.go ----

// Left: fleet.place's refusal does not name the excluded nodes (the waiting: TestExclude_OnlyFittingNodeExcluded_RequestWaits).
func TestExclude_OnlyFittingNodeExcluded_RequestWaitsWithReason(t *testing.T) {
	// Only a has room (b is nearly full). a is excluded, so m waits; it never lands on a.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 3000))
	h.cfg.ExcludeNodes = []string{"a"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000)
	h.step(evTick{})
	r := h.c.dryPlan("m")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "1 node excluded by config: a") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	h.pending(w)
	h.wantState("m", "absent")
	if got := h.waitReasonOf("m"); !strings.Contains(got, "1 node excluded by config: a") {
		t.Fatalf("status wait reason = %q", got)
	}
	h.advance(5 * time.Minute)
	// 0.1.7 review, ES3: an automatic profile is not refused for the
	// exclusion (only a profile that forces an excluded node is): it keeps
	// the ordinary refusal of a request that found no room, and the message
	// says how many nodes are excluded.
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if e.RetryAfter == 0 || !strings.Contains(e.Message, "1 node excluded by config: a") || strings.Count(e.Message, "excluded by config") != 1 {
		t.Fatalf("error = %+v", e)
	}
	if len(h.prober.calls) != 0 {
		t.Fatalf("pre-flight ran: %v", h.prober.calls)
	}
}

// Left: a script's refusal has a Retry-After and no figures of its own (the capacity rule: TestExclude_CapacityLeavesTheExcludedNodeOut).
func TestExclude_CapacityCheckIgnoresExcludedNode(t *testing.T) {
	// a+b together could hold 20000 (15000 each by plan budget); without a they cannot.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 20000)
	if err := h.c.capacity(h.c.cfg.Profiles["m"]); err != nil {
		t.Fatalf("fixture: both nodes should hold it: %v", err)
	}
	h.cfg.ExcludeNodes = []string{"a"}
	w := h.request("m")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.RetryAfter != 0 || e.CapacityMiB != 15000 {
		t.Fatalf("error = %+v, want permanent with capacity 15000", e)
	}
}

// Left: a script profile's plan report does not fill ExcludedBy (all else: TestExclude_RefusalNamesTheEntryAlsoForAnAbsentNode).
//
// 0.1.7: the refusal names the exclude_nodes entry, and a forced node that
// exclude_nodes names is refused even while it is not in the view (an
// excluded agent that is away): only a configuration change fixes it.
func TestExclude_RefusalNamesTheEntryAndCoversAnAbsentNode(t *testing.T) {
	a := ps5("02:00:00:00:00:01", 2, 15000)
	a.Hostname = "ps5-test7"
	h := newHarness(t).nodes(a, ps5("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"ps5-test*", "02:00:00:00:00:31"}
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"02:00:00:00:00:01"} })
	h.llama("g", 8000, func(p *core.Profile) { p.ForceNodes = []string{"02:00:00:00:00:31"} }) // not in the view
	h.step(evTick{})
	for name, entry := range map[string]string{"f": "ps5-test*", "g": "02:00:00:00:00:31"} {
		r := h.c.dryPlan(name)
		if r.Action != PlanReject || !strings.Contains(r.Reason, `exclude_nodes entry "`+entry+`"`) || !strings.Contains(r.Reason, "is excluded by config") ||
			r.ExcludedBy != entry {
			t.Fatalf("%s: plan = %+v", name, r)
		}
		e := h.failed(h.request(name), http.StatusServiceUnavailable, ReasonNodeExcluded)
		if e.RetryAfter != 0 || e.Message != r.Reason {
			t.Fatalf("%s: error = %+v", name, e)
		}
	}
	// Lifting the exclusion makes f work again, untouched.
	nc := cloneCfg(h.cfg)
	nc.ExcludeNodes = nil
	h.step(evConfig{cfg: nc})
	if r := h.c.dryPlan("f"); r.Action != PlanStart {
		t.Fatalf("after lifting: %+v", r)
	}
	h.ready("f")
	h.wantNodes("f", "02:00:00:00:00:01")
}

// Left: the words of the refusal, its reason and its missing Retry-After are the built-in path's (refused at once: TestExclude_TiersOfOnlyExcludedNodes_RefusedAtOnce).
//
// 0.1.7 review, N2-2: an automatic profile whose allow_tiers only excluded
// nodes satisfy can never be placed while the exclusion holds. It is refused
// at once (not after queue_timeout, and not as "cluster busy": nothing is
// busy), with the ordinary reason "does not fit" (a judged refusal, not
// "node excluded", which is kept for profiles that force an excluded node),
// and the message names the exclusion.
func TestExclude_AllowTiersOnlyExcludedNodes_RefusedAtOnce(t *testing.T) {
	b := ps5("b", 4, 15000)
	b.Priority = 2
	h := newHarness(t).nodes(ps5("a", 2, 15000), b)
	h.cfg.ExcludeNodes = []string{"a"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000, func(p *core.Profile) { p.AllowTiers = []int{1} })
	h.step(evTick{})
	if r := h.c.dryPlan("m"); r.Action != PlanReject || r.ExcludedBy != "" || !strings.Contains(r.Reason, "excluded by config") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.RetryAfter != 0 || !strings.Contains(e.Message, "allow_tiers [1] admits only nodes excluded by config: a") {
		t.Fatalf("error = %+v", e)
	}
	if strings.Count(e.Message, "excluded by config") != 1 {
		t.Fatalf("the exclusion is said more than once: %q", e.Message)
	}
}

// ---- from rules_failure_test.go ----

// Left: only a pre-flight resets the quarantine level, and scripts have none (the doubling: TestQuarantine_DoublesPerRepeat).
func TestQuarantine_DoublesPerRepeatAndResetsOnSuccess(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.prober.fail["192.0.2.2:50052"] = probeFail("192.0.2.2:50052")
	w := h.request("m")
	want := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
	for i, d := range want {
		ns := h.c.nodes["a"]
		if got := ns.quarUntil.Sub(h.clk.Now()); got != d {
			t.Fatalf("quarantine %d = %v, want %v", i, got, d)
		}
		h.advance(d) // expires; the entry is placed and probed again
	}
	delete(h.prober.fail, "192.0.2.2:50052")
	h.advance(240 * time.Second)
	h.wantState("m", "starting")
	if ns := h.c.nodes["a"]; ns.quarLevel != 0 || h.c.quarantined("a") {
		t.Fatalf("quarantine not reset: %+v", ns)
	}
	_ = w
}

// Left: a script states its need; there is no need provider to fail.
func TestFailure_NeedProviderError_IsLoadFailureNotCrash(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 0)
	h.needErr["m"] = errors.New("model file: open /models/m.gguf: no such file")
	w := h.request("m")
	h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
	w2 := h.request("m")
	h.failed(w2, http.StatusServiceUnavailable, ReasonBackoff)
}

// Left: with agents a lost node counts at once, not after 30 s (TestFailure_NodeLoss_KillsInstance).
func TestFailure_NodeLoss_After30sKillsInstance(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.autoExit = false
	g := h.ready("m")
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(29 * time.Second)
	h.wantState("m", "ready")
	h.advance(time.Second)
	h.wantState("m", "stopping")
	if modes := h.child("m").stopModes(); len(modes) != 1 || modes[0] != instance.StopKill {
		t.Fatalf("stop modes %v, want SIGKILL", modes)
	}
	_ = g
}

// Left: with agents there is no 30 s count to reset.
func TestFailure_NodeLoss_CounterResetsOnReconnect(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.ready("m")
	h.view.remove("a")
	h.viewChanged()
	h.advance(20 * time.Second)
	h.view.reconnect()
	h.viewChanged()
	h.advance(20 * time.Second)
	h.wantState("m", "ready")
	h.view.set(ps5("a", 2, 7000))
	h.viewChanged()
	h.advance(time.Minute)
	h.wantState("m", "ready")
}

// ---- from rules_fitbeforeevict_test.go ----

// Left: a script waits for a node whose figure is unknown; it is not refused (nothing is stopped: TestFitFirst_UnknownFigureEvictsNothing).
//
// 3: dev is forced onto a (memory figure unknown, nothing on it) and b (qwen
// loaded). The unknown figure refuses dev, and that happens before qwen is
// stopped. (As in TestAgents_ForcedNodeWithUnknownFigureIsRefused, a keeps a
// free figure above min_share, so the placer offers it.)
func TestFitFirst_AgentsUnknownFigureRefusedBeforeEviction(t *testing.T) {
	h := unknownFigureBuiltin(t, 13000)
	e := h.failed(h.request("dev"), http.StatusServiceUnavailable, ReasonForcedDoesNotFit)
	if !strings.Contains(e.Message, "node a") || !strings.Contains(e.Message, "memory figure is unknown") {
		t.Fatalf("message %q", e.Message)
	}
	h.nothingStopped("qwen")
	h.noEntry("dev")
}

// Left: forced_fit_check in fleet membership; scripts refuse that membership (the rule: TestFitFirst_RefusedBeforeEviction).
//
// 4: forced_fit_check reject in fleet membership refuses before eviction.
func TestFitFirst_FleetRejectRefusedBeforeEviction(t *testing.T) {
	h := fitFirstFleet(t, config.ForcedFitReject, 14691)
	e := h.failed(h.request("dev"), http.StatusServiceUnavailable, ReasonForcedDoesNotFit)
	h.wantState("qwen", "ready")
	if st := h.child("qwen").stops; len(st) != 0 {
		t.Fatalf("qwen's child was stopped: %v", st)
	}
	h.noEntry("dev")
	for _, want := range []string{"a", "14691 MiB", "13000 MiB", "even with nothing loaded", "forced_fit_check is reject"} {
		if !strings.Contains(e.Message, want) {
			t.Errorf("message %q lacks %q", e.Message, want)
		}
	}
	if rep := h.c.dryPlan("dev"); rep.Action != PlanReject || !strings.Contains(rep.Reason, "even with nothing loaded") {
		t.Fatalf("plan %+v", rep)
	}
}

// Left: as above, with a pre-flight figure.
//
// 4: with a pre-flight override still in force on the held node, that figure
// was taken while the node was empty, so it is used as is (qwen's share is not
// added on top of it).
func TestFitFirst_FleetRejectUsesTheEmptyPreflightFigure(t *testing.T) {
	h := newHarness(t).nodes(dedicatedPS5("a", 2, 13000))
	h.cfg.Defaults.ForcedFitCheck = config.ForcedFitReject
	h.llama("qwen", 3000)
	h.llama("dev", 14691, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.release(h.ready("qwen")) // pre-flight said 13000 free
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 10000 })
	h.viewChanged()
	h.advance(31 * time.Second)
	e := h.failed(h.request("dev"), http.StatusServiceUnavailable, ReasonForcedDoesNotFit)
	h.wantState("qwen", "ready")
	if !strings.Contains(e.Message, "13000 MiB") || strings.Contains(e.Message, "16000 MiB") {
		t.Fatalf("message %q", e.Message)
	}
}

// Left: as above (the rule: TestFitFirst_FitsOnlyAfterEvictionStillEvicts).
//
// 4: reject mode, dev fits once qwen is gone: evicted and started as before.
func TestFitFirst_FleetRejectFitsAfterEviction(t *testing.T) {
	h := fitFirstFleet(t, config.ForcedFitReject, 11500)
	w := h.request("dev")
	h.wantState("qwen", "absent")
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 13000 })
	h.advance(3 * time.Second)
	h.wantState("dev", "starting")
	h.pending(w)
}

// ---- from rules_forcedgone_test.go ----

// ---- from rules_fullexclusion_test.go ----

// Left: a script's roles run on the nodes it names; nothing else starts on the scheduler's machine.
//
// (a) Excluding the local node removes it as a place for model layers only:
// a llama profile placed on other nodes still starts its host process
// (llama-server) as a child of the scheduler, with RPC devices alone and the
// host's CUDA hidden.
func TestFullExclusion_LlamaHostStillStartsLocally(t *testing.T) {
	h := newHarness(t).nodes(hostNode(7000), ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.ExcludeNodes = []string{"host-1", "a"}
	h.llama("m", 6000)
	h.ready("m")
	h.wantNodes("m", "b")
	argv := h.child("m").argv
	at := func(flag string) string {
		i := slices.Index(argv, flag)
		if i < 0 || i+1 >= len(argv) {
			return ""
		}
		return argv[i+1]
	}
	if at("--rpc") != "192.0.2.4:50052" || at("--device") != "RPC0" {
		t.Fatalf("argv %v", argv)
	}
	if env := llama.ChildEnvOverrides(*h.inst("m").prof, h.inst("m").placement); len(env) != 1 || env[0] != "CUDA_VISIBLE_DEVICES=" {
		t.Fatalf("env %v", env)
	}
	// What b alone cannot hold is refused, naming both excluded nodes.
	h.llama("big", 20000)
	e := h.failed(h.request("big"), http.StatusServiceUnavailable, ReasonDoesNotFit)
	if !strings.Contains(e.Message, "nodes excluded by config and not counted: a, host-1") {
		t.Fatalf("error = %+v", e)
	}
}

// ---- from rules_history_test.go ----

// Left: upload bytes and memory from the load log are the built-in engine's (the rest: TestHistory_LoadStartedAndFinishedOfAScript).
func TestHistory_LoadStartedAndFinishedReady(t *testing.T) {
	h := twoWorkers(t, 2000*mb)
	st := h.one(history.TLoadStarted)
	h.show(st)
	if st.Profile != "m" || st.ModelFile != "m.gguf" || len(st.Nodes) != 2 || st.Nodes[0] != "a" || st.SessionID == "" ||
		st.Severity != history.Info || st.Ts != h.clk.Now().UnixMilli() || st.Data["need_mib"] != 8000 {
		t.Fatalf("%+v", st)
	}
	h.child("m").setSentPeers(map[string]int64{addrA: 1000 * mb, addrB: 1000 * mb})
	setLoad(h, "m", rpcDev(addrA, 3900, 100, 50), rpcDev(addrB, 3800, 100, 50))
	h.advance(20 * time.Second)
	h.healthy("m")
	fin := h.show(h.one(history.TLoadFinished, "outcome", "ready"))
	if fin.SessionID != st.SessionID || fin.Severity != history.Info {
		t.Fatalf("%+v", fin)
	}
	d := fin.Data
	if d["load_s"].(float64) < 20 || d["bytes"].(int64) != 2000*mb || d["bytes_measured"] != true {
		t.Fatalf("data %+v", d)
	}
	if v := d["avg_mb_s"].(float64); v < 90 || v > 101 { // 2000 MB over about 20 s
		t.Fatalf("avg_mb_s %v", v)
	}
	nodes := d["nodes_detail"].([]map[string]any)
	if len(nodes) != 2 || nodes[0]["node"] != "a" || nodes[0]["bytes"].(int64) != 1000*mb || nodes[0]["memory_mib"].(float64) != 4050 ||
		nodes[1]["memory_mib"].(float64) != 3950 {
		t.Fatalf("nodes_detail %+v", nodes)
	}
	h.show(h.one(history.TLearnedNeed))
	// Memory samples around the load: one per shared-memory node at the start and at the end.
	var starts, ends int
	for _, e := range h.of(history.TNodeMemory) {
		switch e.Data["reason"] {
		case "load_start":
			starts++
		case "load_end":
			ends++
		}
	}
	if starts != 2 || ends != 2 {
		t.Fatalf("nodeMemory samples: %d at load start, %d at load end, want 2 and 2", starts, ends)
	}
	var mem history.Event
	for _, e := range h.of(history.TNodeMemory) {
		if e.Data["reason"] == "load_end" {
			mem = e
		}
	}
	h.show(mem)
	if mem.Data["total_mib"] != 16000 || mem.Data["used_mib"] != 1000 || mem.Data["budget_mib"] != 14000 || len(mem.Nodes) != 1 {
		t.Fatalf("%+v", mem.Data)
	}
}

// Left: a script's load has no measured upload that could stall.
func TestHistory_LoadStalledAndFailed(t *testing.T) {
	h, _ := stallHarness(t)
	h.autoExit = false
	sentAt(h, 549, 0)
	h.advance(182 * time.Second)
	st := h.show(h.one(history.TLoadStalled))
	if st.Severity != history.Error || st.Data["bytes_sent"].(int64) != 549 || st.Data["limit_s"].(float64) != 180 {
		t.Fatalf("%+v", st)
	}
	fin := h.show(h.one(history.TLoadFinished, "outcome", "failed"))
	if fin.Severity != history.Error || !strings.Contains(fin.Data["reason"].(string), "load stalled") || fin.SessionID != st.SessionID {
		t.Fatalf("%+v", fin)
	}
	bo := h.show(h.one(history.TProfileBackedOff))
	if bo.Profile != "m" || bo.Data["for_s"].(float64) != 60 {
		t.Fatalf("%+v", bo)
	}
}

// Left: recovery requests are sent in fleet membership only, which scripts refuse (the rest: TestHistory_NodeLostWorkerHungAndReturn).
func TestHistory_NodeLostWorkerHungRecoveryAndReturn(t *testing.T) {
	h := lostHarnessBuiltin(t, recoveryCfg())
	g := h.ready("m") // a request in flight
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(31 * time.Second)
	lost := h.show(h.one(history.TNodeLost))
	if lost.Severity != history.Error || lost.Nodes[0] != "a" || lost.Profile != "m" || lost.Data["in_flight"] != 1 {
		t.Fatalf("%+v", lost)
	}
	hung := h.show(h.one(history.TWorkerHealth, "state", "hung"))
	if hung.Severity != history.Error || hung.Nodes[0] != "a" || hung.Data["node_lost"] != true {
		t.Fatalf("%+v", hung)
	}
	h.show(h.one(history.TNodeQuarantined))
	un := h.show(h.one(history.TInstanceUnloaded, "reason", "node loss"))
	if un.Severity != history.Warn {
		t.Fatalf("%+v", un)
	}
	req := h.show(h.one(history.TRecoveryRequest))
	if req.Data["action"] != "restart_rpc_server" || req.Nodes[0] != "a" {
		t.Fatalf("%+v", req)
	}
	resp := h.show(h.one(history.TRecoveryResponse))
	if resp.Data["http_status"] != 200 || resp.Data["outcome"] != RecoveryStored || resp.Severity != history.Info {
		t.Fatalf("%+v", resp)
	}
	// The node reports what it did.
	h.view.modify("a", func(n *core.Node) {
		n.Recovery = core.RecoveryOutcome{Present: true, Action: "restart_rpc_server", At: h.clk.Now().UnixMilli(), Outcome: "ok",
			Nonce: req.Data["nonce"].(string), DurationMs: 4200}
	})
	h.viewChanged()
	out := h.show(h.one(history.TRecoveryOutcome))
	if out.Data["ours"] != true || out.Data["outcome"] != "ok" {
		t.Fatalf("%+v", out)
	}
	h.view.modify("a", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	ok := h.one(history.TWorkerHealth, "state", "ok")
	if ok.Severity != history.Info || ok.Data["previous"] != "hung" || ok.Data["hung_for_s"].(float64) < 30 {
		t.Fatalf("%+v", ok)
	}
	_ = g
}

// Left: recovery requests are sent in fleet membership only, which scripts refuse.
func TestHistory_RecoveryRefusedStopsAndIsRecorded(t *testing.T) {
	h := hungHarness(t, "a", recoveryCfg(threeSteps))
	h.rposter.script = []recResp{{status: 409, body: "busy"}}
	h.goLive()
	r := h.show(h.one(history.TRecoveryResponse, "http_status", 409))
	if r.Severity != history.Warn || r.Data["outcome"] != RecoveryRefused || r.Data["body"] != "busy" {
		t.Fatalf("%+v", r)
	}
	s := h.show(h.one(history.TRecoveryStopped))
	if s.Severity != history.Warn || s.Data["http_status"] != 409 {
		t.Fatalf("%+v", s)
	}
}

// Left: scripts have no pre-flight probe (the quarantine: TestHistory_QuarantineBeginsAndEnds).
func TestHistory_PreflightFailureAndQuarantine(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.prober.fail[addrA] = probeFail(addrA)
	h.request("m")
	e := h.show(h.one(history.TPreflightFailed))
	if e.Severity != history.Warn || e.Nodes[0] != "a" || e.Data["kind"] == nil {
		t.Fatalf("%+v", e)
	}
	q := h.show(h.one(history.TNodeQuarantined))
	if q.Data["for_s"].(float64) != 30 || q.Data["level"] != 1 {
		t.Fatalf("%+v", q)
	}
	h.advance(31 * time.Second)
	h.show(h.one(history.TQuarantineEnded))
}

// Left: a script has no needs_mib to compare with a load log.
func TestHistory_NeedsMiBTooLow(t *testing.T) {
	h := newHarness(t).nodes(psNode("a", 2, 12400))
	h.llama("m", 10000)
	h.request("m")
	setLoad(h, "m", rpcDev(addrA, 10500, 400, 300))
	h.healthy("m")
	e := h.show(h.one(history.TNeedsMiBTooLow))
	if e.Severity != history.Warn || e.Data["configured_mib"] != 10000 || e.Data["measured_mib"] != 11200 {
		t.Fatalf("%+v", e)
	}
}

// Left: no worker of a script is watched while its instance runs (script.go gives its nodes no address).
func TestHistory_WorkerSuspect(t *testing.T) {
	h := idlePair(t)
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(7 * time.Second)
	e := h.show(h.one(history.TWorkerHealth, "state", "suspect"))
	if e.Severity != history.Warn || e.Nodes[0] != "a" {
		t.Fatalf("%+v", e)
	}
}

// ---- from rules_loadprogress_test.go ----

// Left: a script's load has no measured or estimated upload (its elapsed time: TestLoadProgress_ElapsedOnlyWhileLoading).
func TestLoadProgress_EstimatedFromSlowestLink(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.advance(50 * time.Second)
	s := h.loadStatus("m")
	near(t, "load_elapsed_s", s.LoadElapsedS, 50, 0.5)
	if s.LoadBytesTotal == nil || *s.LoadBytesTotal != 1100*mb {
		t.Fatalf("load_bytes_total = %v", s.LoadBytesTotal)
	}
	if s.LoadBytesSent != nil {
		t.Fatalf("load_bytes_sent = %d for an estimate", *s.LoadBytesSent)
	}
	near(t, "load_progress", s.LoadProgress, 0.5, 0.01)
	near(t, "load_eta_s", s.LoadEtaS, 50, 1)
	if s.LoadProgressSource == nil || *s.LoadProgressSource != "estimated" {
		t.Fatalf("source = %v", s.LoadProgressSource)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_EstimateCappedBelowOne(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.advance(310 * time.Second) // three times the expected load time, inside the load timeout
	s := h.loadStatus("m")
	near(t, "load_progress", s.LoadProgress, 0.99, 1e-9)
	near(t, "load_eta_s", s.LoadEtaS, 0, 0.5)
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_RateIsSharedBetweenLoadsInProgress(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	for _, n := range []string{"m", "n"} {
		h.llama(n, 8000)
		h.needs[n] = NeedInfo{Need: placer.Measured(8000), FileBytes: 1100 * mb}
		h.request(n)
	}
	h.advance(50 * time.Second)
	for _, n := range []string{"m", "n"} {
		near(t, n+" load_progress", h.loadStatus(n).LoadProgress, 0.25, 0.01) // 5.5 MB/s each
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_BeforeTheChildRunsNothingIsDone(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.autoProbe = false
	h.llama("m", 8000)
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: 1100 * mb}
	h.request("m")
	h.advance(5 * time.Second)
	s := h.loadStatus("m")
	near(t, "load_elapsed_s", s.LoadElapsedS, 5, 0.5)
	near(t, "load_progress", s.LoadProgress, 0, 1e-9)
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_MeasuredWhenTheChildCanBeCounted(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	ch := h.child("m")
	ch.setSent(0, 0, nil) // not connected yet
	h.advance(10 * time.Second)
	ch.setSent(300*mb, 1, nil)
	h.advance(2 * time.Second)
	s := h.loadStatus("m")
	if s.LoadProgressSource == nil || *s.LoadProgressSource != "measured" {
		t.Fatalf("source = %v", s.LoadProgressSource)
	}
	if s.LoadBytesSent == nil || *s.LoadBytesSent != 300*mb {
		t.Fatalf("load_bytes_sent = %v", s.LoadBytesSent)
	}
	near(t, "load_progress", s.LoadProgress, 300.0/1100.0, 1e-3)
	if s.LoadEtaS == nil || *s.LoadEtaS <= 0 {
		t.Fatalf("load_eta_s = %v", s.LoadEtaS)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_MeasuredEtaFollowsTheMeasuredRate(t *testing.T) {
	h := loadingHarness(t, 1000*mb)
	ch := h.child("m")
	ch.setSent(0, 0, nil)
	// 50 MB/s measured: 100 MB more every 2 s.
	for i := 1; i <= 8; i++ {
		ch.setSent(int64(i)*100*mb, 1, nil)
		h.advance(2 * time.Second)
	}
	s := h.loadStatus("m") // 800 MB of 1000 MB sent, 200 MB left at 50 MB/s
	near(t, "load_progress", s.LoadProgress, 0.8, 0.02)
	near(t, "load_eta_s", s.LoadEtaS, 4, 1.5)
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_MeasuredNeverReachesOneBeforeReady(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.child("m").setSent(1100*mb, 1, nil) // everything acked, model not ready yet
	h.advance(3 * time.Second)
	s := h.loadStatus("m")
	near(t, "load_progress", s.LoadProgress, 0.99, 1e-9)
	if s.LoadBytesSent == nil || *s.LoadBytesSent != 1100*mb {
		t.Fatalf("load_bytes_sent = %v", s.LoadBytesSent)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_MeasuredNeverGoesBackwards(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	ch := h.child("m")
	ch.setSent(500*mb, 1, nil)
	h.advance(2 * time.Second)
	ch.setSent(200*mb, 1, nil) // a socket closed: the sum dropped
	h.advance(2 * time.Second)
	if s := h.loadStatus("m"); s.LoadBytesSent == nil || *s.LoadBytesSent != 500*mb {
		t.Fatalf("load_bytes_sent = %v, want 500 MB", s.LoadBytesSent)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_ReadErrorFallsBackToTheEstimate(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	ch := h.child("m")
	ch.setSent(300*mb, 1, nil)
	h.advance(2 * time.Second)
	ch.setSent(0, 0, errors.New("netlink: busy"))
	h.advance(10 * time.Second)
	s := h.loadStatus("m")
	if s.LoadProgressSource == nil || *s.LoadProgressSource != "estimated" || s.LoadBytesSent != nil {
		t.Fatalf("source %v sent %v after a read error", s.LoadProgressSource, s.LoadBytesSent)
	}
	near(t, "load_progress", s.LoadProgress, 12.0/100.0, 0.02)
	// The scheduler keeps trying: a good read is measured again.
	ch.setSent(400*mb, 1, nil)
	h.advance(2 * time.Second)
	if s := h.loadStatus("m"); s.LoadProgressSource == nil || *s.LoadProgressSource != "measured" {
		t.Fatalf("source %v after recovery", s.LoadProgressSource)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_NoSocketsYetIsStillAnEstimate(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.child("m").setSent(0, 0, nil) // the child has not connected yet
	h.advance(5 * time.Second)
	s := h.loadStatus("m")
	if s.LoadProgressSource == nil || *s.LoadProgressSource != "estimated" || s.LoadBytesSent != nil {
		t.Fatalf("source %v sent %v", s.LoadProgressSource, s.LoadBytesSent)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_UnsupportedPlatformIsAskedOnlyOnce(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.advance(30 * time.Second)
	if n := h.child("m").sentCalls(); n != 1 {
		t.Fatalf("an unsupported counter was asked %d times", n)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_SampledAtMostOncePerSecond(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	ch := h.child("m")
	ch.setSent(1*mb, 1, nil)
	h.advance(20 * time.Second)
	if n := ch.sentCalls(); n < 15 || n > 21 {
		t.Fatalf("%d samples in 20 s, want about one per second", n)
	}
	// An event storm does not make more samples.
	before := ch.sentCalls()
	for i := 0; i < 50; i++ {
		h.step(evTick{})
	}
	if n := ch.sentCalls(); n != before {
		t.Fatalf("%d extra samples from ticks within the same second", n-before)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_SamplingNeverRunsInsideTheStep(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	ch := h.child("m")
	ch.setSent(1*mb, 1, nil)
	h.autoSample = false // the runner would do this off the event loop
	before := ch.sentCalls()
	h.advance(10 * time.Second)
	if n := ch.sentCalls(); n != before {
		t.Fatalf("the core called SentBytes itself %d times", n-before)
	}
	// With no answer ever arriving the status still has an estimate.
	near(t, "load_progress", h.loadStatus("m").LoadProgress, 0.10, 0.02)
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_SampleAfterTheLoadIsIgnored(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	in := h.inst("m")
	h.healthy("m")
	h.step(evLoadSample{iid: in.iid, bytes: 5, sockets: 1}) // late result
	s := h.loadStatus("m")
	if s.LoadElapsedS != nil || s.LoadProgress != nil || s.LoadBytesTotal != nil {
		t.Fatalf("a ready instance shows load fields: %+v", s)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_BytesTotalIsTheRemoteShareOfTheFile(t *testing.T) {
	h := newHarness(t).nodes(hostNode(7000), ps5("a", 2, 15000))
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes = []string{"host-1", "a"}
		p.TensorSplit = []int{1, 3}
	})
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: 4000 * mb}
	h.request("m")
	h.wantState("m", "starting")
	s := h.loadStatus("m")
	if s.LoadBytesTotal == nil || *s.LoadBytesTotal != 3000*mb {
		t.Fatalf("load_bytes_total = %v, want 3000 MB (3/4 of the file goes to the worker)", s.LoadBytesTotal)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_NoKnownLinkSpeedMeansNoEstimate(t *testing.T) {
	n := ps5("a", 2, 15000)
	n.LinkMBs = 0
	h := newHarness(t).nodes(n)
	h.llama("m", 8000)
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: 1100 * mb}
	h.request("m")
	h.advance(10 * time.Second)
	s := h.loadStatus("m")
	if s.LoadBytesTotal == nil || s.LoadElapsedS == nil {
		t.Fatalf("status %+v", s)
	}
	if s.LoadProgress != nil || s.LoadEtaS != nil || s.LoadProgressSource != nil {
		t.Fatalf("an estimate without a link speed: %+v", s)
	}
}

// Left: a script's load has no measured or estimated upload.
func TestLoadProgress_RunningListCarriesLoadProgress(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.advance(50 * time.Second)
	got := h.c.runningList()
	if len(got) != 1 || got[0].Profile != "m" || got[0].State != RunningStarting {
		t.Fatalf("running %+v", got)
	}
	near(t, "running load_progress", got[0].LoadProgress, 0.5, 0.01)
	h.healthy("m")
	if got := h.c.runningList(); got[0].LoadProgress != nil {
		t.Fatalf("a ready instance has load_progress %v", *got[0].LoadProgress)
	}
}

// Left: a script's load has no measured or estimated upload (the lines: TestLoadProgress_LoggedEvery30SecondsUntilReady).
func TestLoadProgress_LoggedEvery30Seconds(t *testing.T) {
	h := loadingHarness(t, 1100*mb)
	h.advance(29 * time.Second)
	if n := len(h.logs.find("load progress")); n != 0 {
		t.Fatalf("%d lines before 30 s", n)
	}
	h.advance(2 * time.Second)
	r := h.mustLog("load progress", "profile", "m")
	h.mustHaveAttrs(r, "elapsed", "percent", "eta", "source", "bytes_total")
	if r.Level.String() != "INFO" {
		t.Fatalf("level %v", r.Level)
	}
	h.advance(60 * time.Second)
	if n := len(h.logs.find("load progress", "profile", "m")); n != 3 {
		t.Fatalf("%d lines after 91 s, want 3", n)
	}
	h.healthy("m")
	h.advance(120 * time.Second)
	if n := len(h.logs.find("load progress", "profile", "m")); n != 3 {
		t.Fatalf("logging went on after ready: %d lines", n)
	}
}

// ---- from rules_loadreport_test.go ----

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_WorkerTotalsFollowTheTensorSplit(t *testing.T) {
	h := twoWorkers(t, 4000*mb, 1, 3)
	r := h.report("m")
	if len(r.Workers) != 2 || r.Workers[0].BytesTotal != 1000*mb || r.Workers[1].BytesTotal != 3000*mb {
		t.Fatalf("workers %+v, want 1000 MB and 3000 MB", r.Workers)
	}
	if r.Workers[0].Addr != addrA || r.Workers[1].Addr != addrB {
		t.Fatalf("workers out of --rpc order: %+v", r.Workers)
	}
	if r.BytesTotal == nil || *r.BytesTotal != 4000*mb {
		t.Fatalf("bytes_total = %v", r.BytesTotal)
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_EvenSplitGivesEqualShares(t *testing.T) {
	h := twoWorkers(t, 3000*mb)
	r := h.report("m")
	if r.Workers[0].BytesTotal != 1500*mb || r.Workers[1].BytesTotal != 1500*mb {
		t.Fatalf("workers %+v", r.Workers)
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_WorkerTotalsAreCorrectedFromTheChildLog(t *testing.T) {
	h := twoWorkers(t, 14000*mb)
	ch := h.child("m")
	// The real child labels both workers RPC0[...]: the address tells them apart.
	ch.mu.Lock()
	ch.load = engine.LoadStats{Devices: []engine.DeviceMem{
		{Name: "CPU_Mapped", Host: true, ModelMiB: 360},
		{Name: "RPC0[" + addrA + "]", ModelMiB: 6686.84},
		{Name: "RPC0[" + addrB + "]", ModelMiB: 6615.53},
	}}
	ch.mu.Unlock()
	r := h.report("m")
	want0, want1 := int64(math.Round(6686.84*mibBytes)), int64(math.Round(6615.53*mibBytes))
	if r.Workers[0].BytesTotal != want0 || r.Workers[1].BytesTotal != want1 {
		t.Fatalf("workers %+v, want %d and %d (MiB x 1048576)", r.Workers, want0, want1)
	}
	if r.BytesTotal == nil || *r.BytesTotal != 14000*mb {
		t.Fatalf("overall bytes_total changed: %v", r.BytesTotal)
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_WorkerStatesFollowTheUpload(t *testing.T) {
	h := twoWorkers(t, 2000*mb) // 1000 MB each
	ch := h.child("m")
	step := func(sa, sb int64) *LoadReport {
		ch.setSentPeers(map[string]int64{addrA: sa, addrB: sb})
		h.advance(2 * time.Second)
		return h.report("m")
	}
	r := step(200_000, 0) // handshake only
	wantStates(t, r, "waiting", "waiting")
	if r.Source == nil || *r.Source != "measured" || r.Workers[0].BytesSent == nil || *r.Workers[0].BytesSent != 200_000 {
		t.Fatalf("report %+v", r)
	}
	r = step(400*mb, 0)
	wantStates(t, r, "receiving", "waiting")
	r = step(995*mb, 0) // within 1% of its total
	wantStates(t, r, "done", "waiting")
	r = step(1000*mb, 600_000) // b has only handshake bytes
	wantStates(t, r, "done", "waiting")
	r = step(900*mb, 5*mib)               // each state follows that worker's own bytes only
	wantStates(t, r, "done", "receiving") // a stays done: its bytes never go backwards
	r = step(1000*mb, 1000*mb)
	wantStates(t, r, "done", "done")
	if r.Workers[1].BytesSent == nil || *r.Workers[1].BytesSent != 1000*mb {
		t.Fatalf("workers %+v", r.Workers)
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_WorkerBytesNeverGoBackwards(t *testing.T) {
	h := twoWorkers(t, 2000*mb)
	ch := h.child("m")
	ch.setSentPeers(map[string]int64{addrA: 800 * mb, addrB: 0})
	h.advance(2 * time.Second)
	ch.setSentPeers(map[string]int64{addrA: 300 * mb, addrB: 10 * mb}) // a's socket closed
	h.advance(2 * time.Second)
	r := h.report("m")
	if *r.Workers[0].BytesSent != 800*mb || *r.Workers[1].BytesSent != 10*mb {
		t.Fatalf("workers sent %d and %d", *r.Workers[0].BytesSent, *r.Workers[1].BytesSent)
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_EstimateOmitsPerWorkerBytesAndGuessesNoState(t *testing.T) {
	h := twoWorkers(t, 2200*mb) // no byte counting on this fake child
	h.advance(30 * time.Second)
	r := h.report("m")
	if r.Source == nil || *r.Source != "estimated" || r.Progress == nil || *r.Progress <= 0 || r.BytesSent != nil {
		t.Fatalf("report %+v", r)
	}
	for _, w := range r.Workers {
		if w.BytesSent != nil || w.State != "waiting" || w.BytesTotal != 1100*mb {
			t.Fatalf("worker %+v", w)
		}
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
func TestLoadReport_NoPerWorkerFiguresMeansNoGuessing(t *testing.T) {
	h := twoWorkers(t, 2000*mb)
	h.child("m").setSent(500*mb, 1, nil) // a sum without per-worker figures
	h.advance(2 * time.Second)
	r := h.report("m")
	if r.Source == nil || *r.Source != "measured" || r.BytesSent == nil {
		t.Fatalf("report %+v", r)
	}
	for _, w := range r.Workers {
		if w.BytesSent != nil || w.State != "waiting" {
			t.Fatalf("worker %+v", w)
		}
	}
}

// Left: a script's load has no measured or estimated upload and lists no workers.
//
// Real reading from hardware: the upload order was worker 1, 3, 2, so a worker
// is never judged by what a later one in the --rpc order has done.
func TestLoadReport_WorkerStateIgnoresOtherWorkers(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000), ps5("c", 6, 15000))
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes = []string{"a", "b", "c"}
		p.TensorSplit = []int{1, 1, 1}
	})
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: 18375686226}
	h.request("m")
	h.wantState("m", "starting")
	peers := h.inst("m").peers
	if len(peers) != 3 {
		t.Fatalf("peers = %v", peers)
	}
	h.inst("m").workerEst = []int64{6443740692, 5935789507, 5996156027}
	h.child("m").setSentPeers(map[string]int64{peers[0]: 6443824024, peers[1]: 5142, peers[2]: 4268583552})
	h.advance(2 * time.Second)
	wantStates(t, h.report("m"), "done", "waiting", "receiving")
}

// Left: a script's load report lists no workers (the rest: the test of the same name without Builtin).
func TestLoadReport_StatusCarriesTheSameReportBuiltin(t *testing.T) {
	h := twoWorkers(t, 2000*mb)
	h.advance(5 * time.Second)
	st := h.loadStatus("m")
	if st.Load == nil || st.Load.SessionID != h.report("m").SessionID || len(st.Load.Workers) != 2 {
		t.Fatalf("status load %+v", st.Load)
	}
	h.healthy("m")
	if h.loadStatus("m").Load != nil || h.report("m") != nil {
		t.Fatal("a ready instance still has a load report")
	}
}

// Left: a script's load report lists no workers (the rest: the test of the same name without Builtin).
func TestRecentLoads_ReadyAttemptBuiltin(t *testing.T) {
	h := twoWorkers(t, 2000*mb)
	id := h.report("m").SessionID
	h.advance(215 * time.Second)
	h.healthy("m")
	got := h.recent()
	if len(got) != 1 {
		t.Fatalf("recent %+v", got)
	}
	o := got[0]
	if o.SessionID != id || o.Model != "m" || o.Outcome != "ready" || o.Reason != "" ||
		strings.Join(o.Workers, ",") != addrA+","+addrB || o.FinishedAt != h.clk.Now().UnixMilli() {
		t.Fatalf("outcome %+v", o)
	}
	near(t, "load_s", &o.LoadS, 215, 0.5)
	if st := h.c.statusDoc(); len(st.RecentLoads) != 1 || st.RecentLoads[0].SessionID != id {
		t.Fatalf("status recent_loads %+v", st.RecentLoads)
	}
}

// Left: a script's load report lists no workers (the rest: the test of the same name without Builtin).
func TestLoadFeed_StartedAndFinishedEventsBuiltin(t *testing.T) {
	h := twoWorkers(t, 2000*mb)
	id := h.report("m").SessionID
	var started *LoadStart
	for _, ev := range h.feedLog {
		if ev.Kind == FeedLoadStarted {
			started = ev.LoadStarted
		}
	}
	if started == nil || started.SessionID != id || started.Model != "m" || started.StartedAt == 0 ||
		strings.Join(started.Workers, ",") != addrA+","+addrB {
		t.Fatalf("started event %+v", started)
	}
	h.healthy("m")
	var fin []*LoadOutcome
	for _, ev := range h.feedLog {
		if ev.Kind == FeedLoadFinished {
			fin = append(fin, ev.Outcome)
		}
	}
	if len(fin) != 1 || !reflect.DeepEqual(*fin[0], h.recent()[0]) {
		t.Fatalf("finished events %+v, recent %+v", fin, h.recent())
	}
}

// ---- from rules_log_test.go ----

// Left: scripts have no pre-flight probe and no local child (the order: TestLog_StartupSequenceOfAScript).
func TestLog_StartupSequence(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	w := &waiter{profile: "m", alias: true, reply: make(chan answer, 2)}
	h.step(evAcquire{w: w})
	h.healthy("m")
	h.granted(w)

	e := h.mustLog("queue entry created", "profile", "m", "alias", true, "waiters", 1)
	if e.Level != slog.LevelInfo {
		t.Errorf("level %v", e.Level)
	}
	pc := h.mustLog("placement chosen", "profile", "m", "need_mib", 8000, "measured", true)
	h.mustHaveAttrs(pc, "nodes", "budgets")
	h.mustLog("pre-flight ok", "node", "a", "free_mib", 15000)
	h.mustHaveAttrs(h.mustLog("pre-flight ok", "node", "a"), "duration")
	cs := h.mustLog("child started", "profile", "m", "port", 5801, "pid", 6801)
	for _, r := range h.logs.all() { // no line holds the command or a helper's address
		if s := fmt.Sprint(r.Msg, r.Attrs); strings.Contains(s, "--rpc") || strings.Contains(s, "192.0.2.") {
			t.Errorf("%s", s)
		}
	}
	h.mustHaveAttrs(cs, "port")
	rd := h.mustLog("instance ready", "profile", "m")
	h.mustHaveAttrs(rd, "load_duration", "memory_mib")

	order := []string{"queue entry created", "placement chosen", "pre-flight ok", "child started", "instance ready"}
	last := -1
	for _, m := range order {
		i := h.logIndex(m)
		if i <= last {
			t.Fatalf("%q out of order (index %d after %d)", m, i, last)
		}
		last = i
	}
}

// Left: scripts have no pre-flight probe (the quarantine: TestLog_AgentUnreachableQuarantineReleaseAndReturn).
func TestLog_PreflightFailureQuarantineReleaseAndReturn(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 8000)
	h.prober.fail["192.0.2.2:50052"] = probeFail("192.0.2.2:50052")
	h.request("m")
	pf := h.mustLog("pre-flight failed", "node", "a", "kind", "timeout")
	if pf.Level != slog.LevelWarn {
		t.Errorf("level %v", pf.Level)
	}
	h.mustHaveAttrs(pf, "err", "duration")
	q := h.mustLog("node quarantined", "node", "a")
	if q.Level != slog.LevelWarn {
		t.Errorf("level %v", q.Level)
	}
	h.mustHaveAttrs(q, "until", "for")
	h.mustLog("instance returned", "profile", "m")
	if len(h.logs.find("node released from quarantine")) != 0 {
		t.Fatal("released too early")
	}
	h.advance(31 * time.Second)
	r := h.mustLog("node released from quarantine", "node", "a")
	if r.Level != slog.LevelInfo {
		t.Errorf("level %v", r.Level)
	}
}

// Left: the variable is the built-in launch's.
//
// Defect 2 at the scheduler: a remote-only placement starts its child with
// CUDA_VISIBLE_DEVICES emptied, a placement with the local node does not.
func TestLaunchEnvHidesHostGPUOnlyForRemoteOnlyPlacements(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), hostNode(8000))
	h.autoStart = false
	h.llama("remote", 8000, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.llama("local", 6000, func(p *core.Profile) { p.ForceNodes = []string{"host-1"} })
	h.request("remote")
	h.request("local")
	if len(h.starts) != 2 {
		t.Fatalf("starts = %d", len(h.starts))
	}
	envOf := func(i int) []string { return h.starts[i].spec.Env }
	if got := strings.Join(envOf(0), ","); got != "CUDA_VISIBLE_DEVICES=" {
		t.Errorf("remote-only env = %q", got)
	}
	if got := envOf(1); len(got) != 0 {
		t.Errorf("local env = %q", got)
	}
}

// Left: device rows of a load log are the built-in engine's.
//
// "devices" in the instance ready line counts the GPU/RPC devices the model
// was placed on, not the host (CPU) rows of the load log.
func TestLog_InstanceReadyCountsPlacedDevicesNotHostRows(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.request("m")
	h.child("m").load = engine.LoadStats{Devices: []engine.DeviceMem{
		{Name: "RPC0[192.0.2.2:50052]", ModelMiB: 7000, KVMiB: 500, ComputeMiB: 100},
		{Name: "CPU_Mapped", Host: true, ModelMiB: 300},
		{Name: "CPU", Host: true, ComputeMiB: 20},
	}}
	h.healthy("m")
	rd := h.mustLog("instance ready", "profile", "m")
	if got := rd.Attrs["devices"]; fmt.Sprint(got) != "1" {
		t.Fatalf("devices = %v, want 1 (one RPC device, two host rows)", got)
	}
}

// Left: scripts have no pre-flight probe.
//
// The raw probe output stays available at debug level; the warning leads
// with the real cause, not the expected CUDA noise.
func TestLog_PreflightFailureLeadsWithCauseAndKeepsRawAtDebug(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	raw := "0.00.021.162 E ggml_cuda_init: failed to initialize CUDA: no CUDA-capable device is detected\n" +
		"/src/ggml/src/ggml-rpc/ggml-rpc.cpp:653: Failed to connect to 192.0.2.2:50052\n"
	h.prober.fail["192.0.2.2:50052"] = &instance.ProbeError{Kind: instance.ProbeExit, Addr: "192.0.2.2:50052",
		Detail: "signal: aborted (core dumped)", Stderr: raw}
	h.request("m")
	w := h.mustLog("pre-flight failed", "node", "a")
	msg := fmt.Sprint(w.Attrs["err"])
	if !strings.Contains(msg, "Failed to connect to 192.0.2.2:50052") || strings.Contains(msg, "CUDA") {
		t.Fatalf("warning err = %q", msg)
	}
	d := h.mustLog("pre-flight raw output", "node", "a")
	if d.Level != slog.LevelDebug || !strings.Contains(fmt.Sprint(d.Attrs["stderr"]), "ggml_cuda_init") {
		t.Fatalf("debug record = %+v", d)
	}
}

// ---- from rules_losthung_test.go ----

// Left: recovery requests are sent in fleet membership only, which scripts refuse.
func TestRecovery_RefusedRequestStopsTheSequenceForTheEpisode(t *testing.T) {
	for _, code := range []int{400, 403, 404, 409, 410, 422, 429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			h := hungHarness(t, "a", recoveryCfg(threeSteps, func(r *config.Recovery) {
				r.StepWait = 100 * time.Second
				r.MinInterval = 60 * time.Second
			}))
			h.rposter.script = []recResp{{status: code, body: `{"error":"no"}`}}
			h.goLive()
			h.wantPosts(1)
			h.advance(30 * time.Minute) // far past every step_wait: a refused restart must not be followed by a reboot
			h.wantPosts(1)
			w := h.logs.find("recovery sequence stopped", "node", "a")
			if len(w) != 1 || w[0].Level.String() != "WARN" || fmt.Sprint(w[0].Attrs["status"]) != fmt.Sprint(code) ||
				w[0].Attrs["action"] != "restart_rpc_server" {
				t.Fatalf("stopped log %+v", w)
			}
			// The stop is for this episode only: a new episode starts the sequence again.
			h.wprober.setDown(addrA, false)
			h.advance(15 * time.Second)
			h.wantHealth("a", HealthOK)
			h.view.stale()
			h.wprober.setDown(addrA, true)
			h.advance(130 * time.Second)
			h.wantHealth("a", HealthHung)
			h.goLive()
			h.advance(70 * time.Second)
			ps := h.wantPosts(2)
			if got := ps[1].record(t).Action; got != "restart_rpc_server" {
				t.Fatalf("the new episode starts the sequence again, but sent %s", got)
			}
		})
	}
}

// Left: recovery requests are sent in fleet membership only, which scripts refuse.
func TestRecovery_ServerErrorStillRetriesAndEscalates(t *testing.T) {
	h := hungHarness(t, "a", recoveryCfg(threeSteps, func(r *config.Recovery) { r.StepWait = 100 * time.Second; r.MinInterval = 60 * time.Second }))
	h.rposter.script = []recResp{{status: 503}, {status: 200}}
	h.goLive()
	h.advance(10 * time.Second)
	h.wantPosts(2) // the first send and its one retry
	if h.logs.find("recovery sequence stopped") != nil {
		t.Fatal("a 5xx must not stop the sequence")
	}
	h.advance(5 * time.Minute)
	h.wantPosts(4) // the retry, then restart_docker and reboot
}

// Left: recovery requests are sent in fleet membership only, which scripts refuse, and node loss counts at once there, not after 30 s (the tracking: TestNodeLoss_KeepsTrackingTheNodeAsHungUntilItIsBack).
func TestNodeLoss_KeepsTrackingTheNodeAsHungUntilItReturns(t *testing.T) {
	h := lostHarnessBuiltin(t, recoveryCfg())
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(29 * time.Second)
	h.wantState("m", "ready")
	if got := h.nodeHealth("a"); got != nil && got.State == HealthHung {
		t.Fatalf("hung before node loss: %+v", got)
	}
	h.advance(2 * time.Second) // 31 s: node loss kills the instance
	h.wantState("m", "absent")
	got := h.wantHealth("a", HealthHung)
	if got.Channels.Heartbeat != ChanSilent || got.Channels.Upload != ChanUnknown || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	if got.SilentForS["heartbeat"] < 29 {
		t.Fatalf("silent_for_s %+v: the episode starts when the node went missing", got.SilentForS)
	}
	if !h.c.quarantined("a") || h.c.quarantined("b") {
		t.Fatal("a must be quarantined, b not")
	}
	if h.nodeHealth("b") != nil && h.nodeHealth("b").State != HealthOK {
		t.Fatalf("b: %+v", h.nodeHealth("b"))
	}
	// CR-9 review, B8: node loss is logged as node loss, not as a hung worker.
	if w := h.logs.find("worker hung", "node", "a"); len(w) != 0 {
		t.Fatalf("node loss logged as worker hung %d times", len(w))
	}
	if w := h.logs.find("worker node lost; kept as hung until it is back", "node", "a"); len(w) != 1 {
		t.Fatalf("node loss logged %d times", len(w))
	}
	if q := h.logs.find("node quarantined", "node", "a"); len(q) != 1 || !strings.Contains(fmt.Sprint(q[0].Attrs["err"]), "node lost") ||
		strings.Contains(fmt.Sprint(q[0].Attrs["err"]), "worker hung") {
		t.Fatalf("quarantine records %+v", q)
	}
	// Still tracked, with no instance using it, for as long as it stays gone.
	h.advance(10 * time.Minute)
	h.wantHealth("a", HealthHung)
	if h.logs.find("worker health no longer tracked") != nil {
		t.Fatal("tracking dropped while the node is still gone")
	}
	// Exactly one recovery request, sent on the live view.
	ps := h.wantPosts(1)
	if rec := ps[0].record(t); rec.TargetNodeID != "a" || rec.Action != "restart_rpc_server" {
		t.Fatalf("record %+v", rec)
	}
	if rs := h.recoveryOf("a"); rs == nil || rs.EpisodeStarted == nil || rs.Step != 1 {
		t.Fatalf("recovery status %+v", rs)
	}
	// The node comes back: recovered is logged with the duration, state clears.
	h.view.modify("a", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	w := h.logs.find("worker recovered", "node", "a")
	if len(w) != 1 || w[0].Level.String() != "INFO" || w[0].Attrs["hung_for"] == nil {
		t.Fatalf("recovered log %+v", w)
	}
	h.advance(time.Second)
	if got := h.nodeHealth("a"); got != nil {
		t.Fatalf("health %+v, want cleared", got)
	}
	if rs := h.recoveryOf("a"); rs.EpisodeStarted != nil || rs.Step != 0 {
		t.Fatalf("recovery episode not reset: %+v", rs)
	}
	h.advance(10 * time.Minute)
	h.wantPosts(1)
}

// Left: recovery requests are sent in fleet membership only, which scripts refuse (the state: TestNodeLoss_NodeAbsentFromTheViewIsShownHung).
func TestNodeLoss_NodeAbsentFromTheViewIsShownHungToo(t *testing.T) {
	h := lostHarnessBuiltin(t, recoveryCfg())
	h.view.remove("a")
	h.viewChanged()
	h.advance(40 * time.Second)
	h.wantState("m", "absent")
	h.wantHealth("a", HealthHung)
	h.wantPosts(1)
	h.view.set(ps5("a", 2, 15000))
	h.viewChanged()
	h.advance(time.Second)
	if got := h.nodeHealth("a"); got != nil && got.State == HealthHung {
		t.Fatalf("still hung: %+v", got)
	}
}

// Left: recovery requests are sent in fleet membership only, which scripts refuse (the rule: TestNodeLoss_StaleViewDoesNotDecideItIsBack).
func TestNodeLoss_StaleViewDoesNotDecideTheNodeIsBack(t *testing.T) {
	h := lostHarnessBuiltin(t, recoveryCfg())
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(40 * time.Second)
	h.wantHealth("a", HealthHung)
	h.view.stale() // no bytes arrive: after stale_after (60 s) the view is not live
	h.advance(65 * time.Second)
	h.wantHealth("a", HealthHung)
	h.view.modify("a", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	h.advance(5 * time.Second)
	h.wantHealth("a", HealthHung) // the return is not believed on a stale view
	h.view.fresh()
	h.advance(time.Second)
	if got := h.nodeHealth("a"); got != nil && got.State == HealthHung {
		t.Fatalf("still hung: %+v", got)
	}
}

// Left: with agents a node is lost at once, before it can be hung.
//
// The node-loss rule that fires for a node already hung (heartbeat and probe
// both silent) leaves it hung with its original episode.
func TestNodeLoss_AlreadyHungNodeKeepsItsEpisodeStart(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.Defaults.WorkerProbeInterval = 5 * time.Second
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	h.release(h.ready("m"))
	h.wprober.setDown(addrA, true)
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(25 * time.Second)
	got := h.wantHealth("a", HealthHung)
	since := got.Since
	h.advance(10 * time.Second) // node loss at 30 s
	h.wantState("m", "absent")
	got = h.wantHealth("a", HealthHung)
	if got.Since != since {
		t.Fatalf("episode start changed: %d -> %d", since, got.Since)
	}
	if n := len(h.logs.find("worker hung", "node", "a")); n != 1 {
		t.Fatalf("worker hung logged %d times", n)
	}
}

// ---- from rules_memsafety_test.go ----

// Left: forced_fit_check applies to built-in profiles only.
func TestPerNodeFit_ForcedOffIsUnchanged(t *testing.T) {
	h := forcedThree(t, config.ForcedFitOff, 27793, 10000)
	w := h.request("f")
	h.wantState("f", "starting")
	h.pending(w)
	if n := len(h.logs.find("forced profile may not fit")); n != 0 {
		t.Fatalf("off mode logged %d warnings", n)
	}
}

// Left: split_skew_margin applies to built-in profiles only.
func TestPerNodeFit_SplitSkewMarginIsConfigurable(t *testing.T) {
	h := forcedThree(t, config.ForcedFitReject, 27793, 10000)
	h.cfg.Defaults.SplitSkewMargin = 0 // 27793 x 34% = 9450 <= 10000
	w := h.request("f")
	h.wantState("f", "starting")
	h.pending(w)
}

// Left: the shares with the split skew margin (without it: TestPerNodeFit_NamedNodesFitWhenEveryNodeHoldsItsShare).
func TestPerNodeFit_ForcedFitsWhenEveryNodeHoldsItsShare(t *testing.T) {
	// Real three-way split, 27793 MiB over budgets of about 12400: 10547,
	// 10547 and 10868 MiB with the margin.
	h := forcedThree(t, config.ForcedFitReject, 27793, 12400)
	w := h.request("f")
	h.wantState("f", "starting")
	h.pending(w)
}

// ---- from rules_neverfits_test.go ----

// Left: forced_fit_check in fleet membership; scripts refuse that membership (the rule: TestNeverFits_HolderYoungerThanMinHold).
//
// Fleet membership with forced_fit_check reject: the same refusal at arrival
// while the holder is younger than min_hold.
func TestNeverFits_FleetRejectHolderYoung(t *testing.T) {
	h := newHarness(t).nodes(dedicatedPS5("a", 2, 13000))
	h.cfg.Defaults.ForcedFitCheck = config.ForcedFitReject
	h.llama("qwen", 3000, func(p *core.Profile) { p.TTL = ptrDur(time.Hour) })
	h.llama("dev", 14691, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.release(h.ready("qwen"))
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 10000 })
	h.viewChanged()
	e := h.failed(h.request("dev"), http.StatusServiceUnavailable, ReasonForcedDoesNotFit)
	if !strings.Contains(e.Message, "even with nothing loaded") {
		t.Fatalf("message %q", e.Message)
	}
	h.wantState("qwen", "ready")
	if rep := h.c.dryPlan("dev"); rep.Action != PlanReject || rep.Reason != e.Message {
		t.Fatalf("plan %+v", rep)
	}
}

// ---- from rules_noauto_test.go ----

// Left: fleet.place's refusal does not name the no_auto nodes left out (the placement rule: TestNoAuto_AutoPlacementNeverOnTheOnlyNodeWithRoom).
func TestNoAuto_AutoPlacementSkipsTheOnlyNodeWithRoom(t *testing.T) {
	// Only a has room now (b is nearly full); a is no_auto, so the automatic
	// request waits and never lands there. The wait reason names no_auto_nodes.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 3000))
	h.cfg.NoAutoNodes = []string{"A"}
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000)
	h.step(evTick{})
	if r := h.c.dryPlan("m"); r.Action != PlanQueue || !strings.Contains(r.Reason, "node a is in no_auto_nodes") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	h.pending(w)
	h.wantState("m", "absent")
	h.advance(5 * time.Minute)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if !strings.Contains(e.Message, "no_auto_nodes") {
		t.Fatalf("error = %+v", e)
	}
	if ns := h.c.nodes["a"]; ns != nil && (ns.holder != "" || ns.claim != "") {
		t.Fatalf("no_auto node held or claimed: %+v", ns)
	}
	if len(h.prober.calls) != 0 {
		t.Fatalf("pre-flight ran: %v", h.prober.calls)
	}
}

// Left: as above, and the reason is script refused (the capacity rule: TestNoAuto_CapacityLeavesTheNodeOut).
func TestNoAuto_CapacityCheckIgnoresTheNode(t *testing.T) {
	// a+b together could hold 20000; without a they cannot, so the automatic
	// request fails at once and the message names the no_auto node.
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.NoAutoNodes = []string{"a"}
	h.llama("m", 20000)
	w := h.request("m")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.CapacityMiB != 15000 || !strings.Contains(e.Message, "no_auto_nodes") {
		t.Fatalf("error = %+v", e)
	}
}

// ---- from rules_placement_test.go ----

// Left: scripts have no pre-flight probe.
func TestPreflight_AllSucceed_OverrideAndSplitFromProbe(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 9000), ps5("b", 4, 9000))
	h.llama("m", 13000)
	h.prober.free["192.0.2.2:50052"] = 8500
	h.prober.free["192.0.2.4:50052"] = 9500
	h.request("m")
	h.wantNodes("m", "a", "b")
	argv := h.child("m").Argv()
	// A shared-memory node's budget is the smaller of the fleet figure (9000 -
	// 1000 headroom = 8000) and the pre-flight figure (8500 and 9500 minus
	// 1000): the Vulkan pre-flight overstates what a PS5 can give. The split
	// is 7500:8000 in 32 steps.
	if got := argValue(argv, "--tensor-split"); got != "15,17" && got != "17,15" {
		t.Fatalf("--tensor-split %q, want the smaller of fleet and pre-flight budgets, 7500 and 8000, as 15,17", got)
	}
	if got := argValue(argv, "--rpc"); !strings.Contains(got, "192.0.2.2:50052") || !strings.Contains(got, "192.0.2.4:50052") {
		t.Fatalf("--rpc %q", got)
	}
	ns := h.c.nodes["a"]
	if ns.ovUntil.IsZero() || ns.ovFree != 8500 || !ns.hasPF || ns.emptyPF != 8500 {
		t.Fatalf("override/empty not recorded: %+v", ns)
	}
}

// Left: scripts have no pre-flight probe.
func TestPreflight_ExactFiguresDoNotFit_ReturnedAndOverrideStopsRepeat(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 12000)
	h.prober.free["192.0.2.2:50052"] = 9000 // fleet says 15000; a is really fuller
	h.autoProbe = false
	w := h.request("m")
	first := h.nodesOf("m")
	if !slices.Equal(first, []core.NodeID{"a"}) {
		t.Fatalf("fixture: first placement %v", first)
	}
	h.completeProbes()
	// Returned, then placed again at once on b: the override on a stops a repeat.
	h.wantState("m", "starting")
	h.wantNodes("m", "b")
	h.completeProbes()
	h.healthy("m")
	h.granted(w)
	if h.c.quarantined("a") {
		t.Fatalf("a quarantined for a fit failure")
	}
}

// Left: scripts have no pre-flight probe.
func TestPreflight_LocalNotProbed(t *testing.T) {
	h := newHarness(t).nodes(hostNode(8000))
	h.llama("m", 6000)
	h.request("m")
	if len(h.prober.calls) != 0 {
		t.Fatalf("probed %v", h.prober.calls)
	}
	argv := h.child("m").Argv()
	if argValue(argv, "--device") != "CUDA0" || argValue(argv, "--rpc") != "" {
		t.Fatalf("argv %v", argv)
	}
}

// Left: scripts have no pre-flight probe.
func TestOverride_ExpiresAfter10Minutes(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 12000)
	h.prober.free["192.0.2.2:50052"] = 9000
	w := h.request("m") // returned: does not fit on the exact figure
	h.wantState("m", "absent")
	if got := h.c.freeMiB("a", h.viewNode("a")); got != 9000 {
		t.Fatalf("free = %d, want override 9000", got)
	}
	delete(h.prober.free, "192.0.2.2:50052")
	h.advance(10*time.Minute - time.Second)
	h.wantState("m", "absent")
	h.advance(time.Second)
	h.wantState("m", "starting") // fleet figure used again
	_ = w
}

// Left: scripts have no pre-flight probe.
func TestOverride_ClearedWhenInstanceReleasedAfterChildRan(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.prober.free["192.0.2.2:50052"] = 14000
	h.release(h.ready("m"))
	if h.c.nodes["a"].ovUntil.IsZero() {
		t.Fatalf("no override after pre-flight")
	}
	h.step(evUnload{profile: "m"})
	if !h.c.nodes["a"].ovUntil.IsZero() {
		t.Fatalf("override kept after release")
	}
}

// Left: scripts have no pre-flight probe (a returned entry: TestRule_ReturnedEntryKeepsPlaceInQueue and its like in rules_queue_test.go).
func TestPreflight_NodeFails_QuarantinedAndReturned(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("big", 12000)
	h.llama("m", 12000)
	h.ready("big") // a
	if h.nodesOf("big")[0] != "a" {
		t.Fatalf("fixture: big on %v", h.nodesOf("big"))
	}
	h.cfg.Defaults.DrainAfter = time.Hour
	h.prober.fail["192.0.2.4:50052"] = probeFail("192.0.2.4:50052")
	h.autoProbe = false
	h.view.modify("b", func(n *core.Node) { n.Online = false })
	w := h.request("m") // queued: b offline, a busy
	h.advance(20 * time.Second)
	created, clock := h.entry("m").created, h.entry("m").clock
	h.view.modify("b", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	h.wantState("m", "starting")
	h.completeProbes()
	h.wantState("m", "absent")
	e := h.entry("m")
	if !e.created.Equal(created) || e.clock != clock || len(e.waiters) != 1 || e.waiters[0] != w {
		t.Fatalf("returned entry created %v clock %v waiters %d; want %v %v 1", e.created, e.clock, len(e.waiters), created, clock)
	}
	if !h.c.quarantined("b") || h.c.nodes["b"].holder != "" || h.c.nodes["b"].settle != setNone {
		t.Fatalf("b: quarantined=%v %+v", h.c.quarantined("b"), h.c.nodes["b"])
	}
	h.pending(w)
}

// Left: a refusal by the script carries no figures and a Retry-After (the rule: TestCapacity_NeverHeld_503AtOnceWithFigures).
func TestCapacity_NeverFits_503AtOnceWithFigures(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), laptop("al", 7000))
	h.llama("huge", 40000)
	w := h.request("huge")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if e.NeedMiB != 40000 || e.RequiredMiB != 40000 || e.CapacityMiB != 15000+7800 {
		t.Fatalf("figures need %d required %d capacity %d", e.NeedMiB, e.RequiredMiB, e.CapacityMiB)
	}
	if e.RetryAfter != 0 {
		t.Fatalf("Retry-After = %v: the error is permanent, retrying cannot help", e.RetryAfter)
	}
	h.noEntry("huge")
}

// Left: queue_timeout answers a script cluster busy, also while the view is stale (the wait: TestCapacity_SkippedWhileStale_TimesOut).
func TestCapacity_SkippedWhileStale_TimesOutStale(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("huge", 40000)
	h.view.stale()
	h.advance(61 * time.Second)
	w := h.request("huge")
	h.pending(w)
	h.advance(600 * time.Second)
	h.failed(w, http.StatusServiceUnavailable, ReasonFleetStale)
}

// Left: fleet.place never offers the scheduler's own machine (with a command profile there: TestEligibility_StaleView_RemoteIneligibleLocalIsFine).
func TestEligibility_StaleView_RemoteIneligibleLocalOK(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), hostNode(8000))
	h.llama("m", 6000)
	h.view.stale()
	h.advance(61 * time.Second)
	h.request("m")
	h.wantNodes("m", "host-1")
}

// Left: a script that names two nodes with one name is refused at once.
func TestForced_UnresolvedAndAmbiguousNamesUnavailable(t *testing.T) {
	a := ps5("a", 2, 15000)
	b := ps5("b", 4, 15000)
	a.Hostname, b.Hostname = "twin", "twin"
	h := newHarness(t).nodes(a, b)
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"twin"} })
	if _, err := h.view.Resolve("twin"); !errors.As(err, new(*fleet.AmbiguousError)) {
		t.Fatalf("fixture: %v", err)
	}
	w := h.request("f")
	h.pending(w)
	h.wantState("f", "absent")
	h.view.modify("b", func(n *core.Node) { n.Online = false }) // now unambiguous
	h.viewChanged()
	h.wantState("f", "starting")
	h.wantNodes("f", "a")
}

// Left: the order and split in the built-in launch arguments (for a script: TestNamed_PlacedInTheScriptsOrderWithItsSplit).
func TestForced_PlacedInConfigOrderWithProfileSplit(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), laptop("al", 7800))
	h.llama("bench", 1, func(p *core.Profile) {
		p.ForceNodes = []string{"al", "a"}
		p.TensorSplit = []int{40, 60}
	})
	h.request("bench")
	argv := h.child("bench").Argv()
	if argValue(argv, "--rpc") != "192.0.2.3:50052,192.0.2.2:50052" || argValue(argv, "--tensor-split") != "40,60" {
		t.Fatalf("argv %v", argv)
	}
}

// Left: a script states its ready timeout.
func TestLoadTimeout_FormulaForLlama(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: 11e9}
	h.request("m")
	// 120 s + 2 × 11e9 / 11e6 s = 2120 s
	if got := h.inst("m").loadTimeout; got != 2120*time.Second {
		t.Fatalf("load timeout %v", got)
	}
}

// ---- from rules_queue_test.go ----

// Left: a script that names a node nobody has is refused at once (TestScriptNotNow_UnknownNameRefused), and one that names a lost node after forced_node_grace; no wait for a missing node ends at queue_timeout.
func TestRule_QueueTimeout_503ForcedUnavailable(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"a", "ghost"} })
	w := h.request("f")
	h.advance(600 * time.Second)
	h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
}

// Left: queue_timeout answers a script profile cluster busy, also while the view is stale (TestRule_QueueTimeout_WhileTheViewIsStale).
func TestRule_QueueTimeout_503FleetStale(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.view.stale()
	h.advance(61 * time.Second)
	w := h.request("m")
	h.advance(600 * time.Second)
	h.failed(w, http.StatusServiceUnavailable, ReasonFleetStale)
}

// Left: a script's waiting request is not kept: once the figure without our instance is recorded lower, it is refused as never fitting (the claim and the figure: TestStep4_NoRoomOnTheClaim_DropsItAndRecordsEmpty).
func TestStep4_RefitFails_DropsClaimAndRecordsEmpty(t *testing.T) {
	h := twoBigBuiltin(t)
	h.autoExit = false
	g := h.ready("big")
	h.release(g)
	w := h.request("other")
	h.advance(30 * time.Second)
	h.wantClaim("other", "a")
	// Something else takes memory on a while big stops.
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 9000 })
	h.exitChild(h.inst("big").iid, instanceExit(0))
	h.step(evTick{})
	h.advance(3 * time.Second) // settle + fetch: a has 9000 free, budget 8000 < 12000
	// just released: the claim waits for figures after the window (AS1)
	h.wantClaim("other", "a")
	h.advance(30 * time.Second)
	h.viewChanged()
	h.noClaim("other")
	ns := h.c.nodes["a"]
	if !ns.hasClaim || ns.emptyClaim != 9000 {
		t.Fatalf("empty figure not recorded: %+v", ns)
	}
	if got := h.c.planBudget("a", h.viewNode("a")); got != 8000 {
		t.Fatalf("plan budget = %d, want 9000-1000", got)
	}
	h.pending(w)
	h.wantState("other", "absent")
}

// ---- from rules_reason_test.go ----

// Left: queue_timeout answers a script cluster busy whatever kept it waiting, and the text gives no end of the quarantine (the words: TestReason_NamedNodeTakesNoLoadNow).
func TestReason_QuarantinedNodesThatWouldFit(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000)
	h.step(evTick{})
	for i := 0; i < 8; i++ {
		h.c.quarantine("a", errBoom) // 10 minutes
	}
	r := h.c.dryPlan("m")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "quarantined until") || strings.Contains(r.Reason, "does not fit") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	if got := h.waitReasonOf("m"); !strings.Contains(got, "quarantined until") {
		t.Fatalf("status wait reason = %q", got)
	}
	h.advance(5 * time.Minute)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonNodesQuarantined)
	if !strings.Contains(e.Message, "quarantined until") {
		t.Fatalf("message = %q", e.Message)
	}
}

// Left: as above, for a node without an address.
func TestReason_NodeWithoutAddress(t *testing.T) {
	a := ps5("a", 2, 15000)
	a.Addr = ""
	// b has an address but too little free memory: the only room is on a.
	h := newHarness(t).nodes(a, ps5("b", 4, 3000))
	h.cfg.Defaults.QueueTimeout = 5 * time.Minute
	h.llama("m", 8000)
	h.step(evTick{})
	r := h.c.dryPlan("m")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "node a has no known address") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("m")
	h.advance(5 * time.Minute)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonNodeNoAddress)
	if !strings.Contains(e.Message, "node a has no known address") {
		t.Fatalf("message = %q", e.Message)
	}
}

// Left: fleet.place does not say why nodes were left out.
//
// One PS5 quarantined and the other without an address (the hardware test).
func TestReason_MixedQuarantinedAndNoAddress(t *testing.T) {
	b := ps5("b", 4, 15000)
	b.Addr = ""
	h := newHarness(t).nodes(ps5("a", 2, 15000), b, ps5("c", 6, 3000))
	h.llama("m", 8000, func(p *core.Profile) { p.AllowTiers = []int{1} })
	h.step(evTick{})
	h.c.quarantine("a", errBoom)
	r := h.c.dryPlan("m")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "quarantined until") || !strings.Contains(r.Reason, "node b has no known address") {
		t.Fatalf("plan = %+v", r)
	}
}

// Left: queue_timeout answers a script cluster busy (waiting for a named absent node: TestScriptNotNow_ReRegisterAfterRestart).
//
// A forced profile whose node is absent still queues (it may come online);
// only the reason text is specific.
func TestReason_ForcedNodeNotInFleetStillQueues(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.cfg.Defaults.ForcedNodeGrace = time.Hour // keep the fail-fast out of this test
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"a", "ghost"} })
	h.step(evTick{})
	r := h.c.dryPlan("f")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "forced node ghost is not in the fleet view") {
		t.Fatalf("plan = %+v", r)
	}
	w := h.request("f")
	h.pending(w)
	if got := h.waitReasonOf("f"); !strings.Contains(got, "forced node ghost is not in the fleet view") {
		t.Fatalf("status wait reason = %q", got)
	}
	h.advance(600 * time.Second)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
	if !strings.Contains(e.Message, "forced node ghost is not in the fleet view") {
		t.Fatalf("message = %q", e.Message)
	}
}

// ---- from rules_reloadcache_test.go ----

// Left: a script's plan carries no reload-from-cache figures.
//
// The measured case that reloads slowly: 7.0 GB file + 7.5 GB model on a 14
// GB console. The plan says partial, with the share of the file that stays.
func TestReloadPlan_PartialOnTheConsole(t *testing.T) {
	h := reloadConsole(t, true, 7.0, 7.5)
	rep := h.c.dryPlan("m")
	if rep.Action != PlanStart || rep.LoadMode != LoadModeFileRead {
		t.Fatalf("plan %s, mode %q", rep.Action, rep.LoadMode)
	}
	if len(rep.ReloadFromCache) != 1 {
		t.Fatalf("reload %+v", rep.ReloadFromCache)
	}
	r := rep.ReloadFromCache[0]
	if r.ID != "a" || r.Verdict != ReloadPartial || r.CachedPct == nil || *r.CachedPct != 63 {
		t.Fatalf("reload %+v (pct %v)", r, r.CachedPct)
	}
	if r.FileMiB != gbMiB(7.0)+1 && r.FileMiB != gbMiB(7.0) || r.ModelMiB != gbMiB(7.5) || r.MemoryMiB != gbMiB(14) || r.MarginMiB != 2000 || !r.Shared {
		t.Fatalf("figures %+v", r)
	}
}

// Left: a script's plan carries no reload-from-cache figures.
//
// The measured case that reloads fast: 2.7 GB + 2.9 GB.
func TestReloadPlan_FullOnTheConsole(t *testing.T) {
	h := reloadConsole(t, true, 2.7, 2.9)
	rep := h.c.dryPlan("m")
	if len(rep.ReloadFromCache) != 1 || rep.ReloadFromCache[0].Verdict != ReloadFull || rep.ReloadFromCache[0].CachedPct != nil {
		t.Fatalf("reload %+v", rep.ReloadFromCache)
	}
}

// Left: a script's plan carries no reload-from-cache figures.
//
// Pushed weights: the worker does not read the file, so the figure is unknown.
func TestReloadPlan_PushedIsUnknown(t *testing.T) {
	h := reloadConsole(t, false, 2.7, 2.9)
	rep := h.c.dryPlan("m")
	if rep.LoadMode != LoadModePushed || len(rep.ReloadFromCache) != 1 || rep.ReloadFromCache[0].Verdict != ReloadUnknown {
		t.Fatalf("mode %q reload %+v", rep.LoadMode, rep.ReloadFromCache)
	}
}

// Left: a script's plan carries no reload-from-cache figures.
//
// The GPU alone (dedicated memory, no remote worker): local load mode; the
// file share has to fit in the scheduler machine's system memory only.
func TestReloadPlan_LocalDedicatedGPU(t *testing.T) {
	h := newHarness(t).nodes(hostNode(7800))
	h.viewChanged()
	h.c.localSysMiB = 32000
	h.llama("m", 7000)
	h.needs["m"] = NeedInfo{Need: placer.Measured(7000), FileBytes: 7e9}
	rep := h.c.dryPlan("m")
	if rep.LoadMode != LoadModeLocal || len(rep.ReloadFromCache) != 1 {
		t.Fatalf("mode %q reload %+v", rep.LoadMode, rep.ReloadFromCache)
	}
	if r := rep.ReloadFromCache[0]; r.Verdict != ReloadFull || r.MemoryMiB != 32000 || r.Shared {
		t.Fatalf("reload %+v", r)
	}
	// Unknown system memory: unknown.
	h.c.localSysMiB = 0
	if r := h.c.dryPlan("m").ReloadFromCache[0]; r.Verdict != ReloadUnknown {
		t.Fatalf("reload %+v", r)
	}
}

// Left: a script's plan carries no reload-from-cache figures (the status: TestReload_InstanceCarriesTheLoadMode).
//
// A plan with no placement carries neither figure; a loaded instance's plan
// and its status carry the load mode.
func TestReloadPlan_InstanceAndQueue(t *testing.T) {
	h := reloadConsole(t, true, 2.7, 2.9)
	h.llama("huge", 99000)
	if rep := h.c.dryPlan("huge"); rep.LoadMode != "" || rep.ReloadFromCache != nil {
		t.Fatalf("plan without placement: %+v", rep)
	}
	w := h.request("m")
	h.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"a": "l-a"}})
	h.healthy("m")
	h.release(h.granted(w))
	h.advance(time.Second)
	rep := h.c.dryPlan("m")
	if rep.Action != PlanServe || rep.LoadMode != LoadModeFileRead || len(rep.ReloadFromCache) != 1 {
		t.Fatalf("plan %+v", rep)
	}
	st := h.c.statusDoc()
	if len(st.Instances) != 1 || st.Instances[0].LoadMode != LoadModeFileRead {
		t.Fatalf("status %+v", st.Instances)
	}
}

// Left: a script's plan carries no reload-from-cache figures.
//
// loadStarted carries the plan's verdict per node as it was when the load
// was sent (cache_verdict); a later change of the node's cache figure does
// not change the recorded event.
func TestLoadStartedCarriesTheCacheVerdict(t *testing.T) {
	h := reloadConsole(t, true, 7.0, 7.5)
	h.view.modify("a", func(n *core.Node) { n.CachedMiB, n.CachedKnown = 1184, true })
	h.viewChanged()
	plan := h.c.dryPlan("m").ReloadFromCache
	if len(plan) != 1 || plan[0].Verdict != ReloadPartial || plan[0].CachedPct == nil || plan[0].CacheRoomMiB == nil {
		t.Fatalf("plan %+v", plan)
	}
	want := []map[string]any{{"id": "a", "node": h.c.nodeName("a"), "verdict": ReloadPartial, "file_mib": plan[0].FileMiB,
		"cached_pct": *plan[0].CachedPct, "cache_room_mib": *plan[0].CacheRoomMiB}}

	w := h.request("m")
	h.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"a": "l-a"}})
	h.view.modify("a", func(n *core.Node) { n.CachedMiB = 9000 })
	h.viewChanged()
	h.healthy("m")
	h.release(h.granted(w))
	got := h.one(history.TLoadStarted).Data["cache_verdict"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cache_verdict %#v, want %#v", got, want)
	}

	// A node that reports no cache figure: no cache_room_mib.
	h2 := reloadConsole(t, true, 2.7, 2.9)
	h2.request("m")
	h2.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"a": "l-a"}})
	v := h2.one(history.TLoadStarted).Data["cache_verdict"].([]map[string]any)
	if len(v) != 1 || v[0]["verdict"] != ReloadFull || v[0]["cache_room_mib"] != nil || v[0]["cached_pct"] != nil {
		t.Fatalf("cache_verdict %#v", v)
	}
}

// ---- from rules_wording_test.go ----

// Left: fleet membership, which scripts refuse (with agents: TestWording_NamedNodeAbsent).
func TestWording_ForcedNodeAbsent(t *testing.T) {
	for _, agents := range []bool{false, true} {
		h := wordingHarness(t, agents)
		forcedProfileBuiltin(h, "a", "ghost")
		w := h.request("f")
		h.advance(30 * time.Second)
		e := h.failed(w, http.StatusServiceUnavailable, ReasonForcedUnavailable)
		want, other := "forced node ghost is absent from the fleet (for 30s)", "pool"
		if agents {
			want, other = "forced node ghost is absent from the pool (for 30s)", "fleet"
		}
		if !strings.Contains(e.Message, want) || strings.Contains(e.Message, other) {
			t.Errorf("agents %v: message %q, want %q", agents, e.Message, want)
		}
		state := forcedAbsent
		if agents {
			state = "absent from the pool"
		}
		if len(h.logs.find("forced node unavailable; failing the request", "node", "ghost", "state", state)) == 0 {
			t.Errorf("agents %v: no log line with state %q", agents, state)
		}
	}
}

// Left: fleet membership, which scripts refuse; with agents a script waits with its own words.
func TestWording_ForcedNodeNotInView(t *testing.T) {
	for _, agents := range []bool{false, true} {
		h := wordingHarness(t, agents)
		h.cfg.Defaults.ForcedNodeGrace = time.Hour
		h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = []string{"a", "ghost"} })
		h.step(evTick{})
		r := h.c.dryPlan("f")
		want := "forced node ghost is not in the fleet view"
		if agents {
			want = "forced node ghost is not in the pool"
		}
		if r.Action != PlanQueue || !strings.Contains(r.Reason, want) {
			t.Errorf("agents %v: plan %+v, want %q", agents, r, want)
		}
	}
}

// Left: fleet membership, which scripts refuse (with agents: TestWording_SharedBudgetSourceIsTheAgent).
func TestWording_SharedBudgetSource(t *testing.T) {
	for _, agents := range []bool{false, true} {
		h := wordingHarness(t, agents)
		h.step(evTick{})
		n, _ := h.c.node("a")
		_, how := h.c.sharedBudget("a", n)
		want := "shared memory, headroom kept, from fleet figures"
		if agents {
			want = "shared memory, headroom kept, from agent figures"
		}
		if how != want {
			t.Errorf("agents %v: %q, want %q", agents, how, want)
		}
	}
}

// Left: fleet membership, which scripts refuse (with agents: TestWording_ExcludedNodeInPoolLog).
func TestWording_ExcludedNodeLog(t *testing.T) {
	for _, agents := range []bool{false, true} {
		h := wordingHarness(t, agents)
		h.cfg.ExcludeNodes = []string{"a"}
		h.step(evTick{})
		msg := "excluded node in fleet view"
		if agents {
			msg = "excluded node in pool"
		}
		if len(h.logs.find(msg, "node", "a")) == 0 {
			t.Errorf("agents %v: no log line %q", agents, msg)
		}
	}
}

// ---- from rules_workerhealth_test.go ----

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeNotRunWhileTheWorkerReceivesAnUpload(t *testing.T) {
	h, _ := stallHarness(t)
	sentAt(h, 5*mib, 0) // a has at least 1 MiB and is not done: receiving; b is waiting
	h.advance(25 * time.Second)
	if got := h.wprober.callsTo(addrA); got != 0 {
		t.Fatalf("worker a was probed %d times while receiving", got)
	}
	if got := h.wprober.callsTo(addrB); got < 2 {
		t.Fatalf("worker b (waiting) was probed %d times, want it probed every interval", got)
	}
	if ha := h.nodeHealth("a"); ha.Channels.Probe != ChanUnknown {
		t.Fatalf("a probe channel = %s, want unknown (not run)", ha.Channels.Probe)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeNotRunWhileTheUploadIsNotMeasured(t *testing.T) {
	h, _ := stallHarness(t) // the fake child has no byte counter reading
	h.advance(60 * time.Second)
	if a, b := h.wprober.callsTo(addrA), h.wprober.callsTo(addrB); a+b != 0 {
		t.Fatalf("probed %d+%d times while the upload could not be ruled out", a, b)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_UploadChannelSilentIsSuspectAndRecovers(t *testing.T) {
	h, _ := stallHarness(t)
	sentAt(h, 5*mib, 0)
	h.advance(29 * time.Second)
	h.wantHealth("a", HealthOK)
	h.advance(3 * time.Second)
	got := h.wantHealth("a", HealthSuspect)
	if got.Channels.Upload != ChanSilent || got.Channels.Heartbeat != ChanOK || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	if _, ok := got.SilentForS["upload"]; !ok || len(got.SilentForS) != 1 {
		t.Fatalf("silent_for_s %v, want only upload", got.SilentForS)
	}
	h.wantHealth("b", HealthOK) // b receives nothing yet: upload is unknown for it
	sentAt(h, 6*mib, 0)         // bytes move again
	h.advance(2 * time.Second)
	got = h.wantHealth("a", HealthOK)
	if got.Channels.Upload != ChanOK || len(got.SilentForS) != 0 {
		t.Fatalf("after growth %+v", got)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_NoProbeWithARequestInFlightByDefault(t *testing.T) {
	h := idlePair(t)
	n := h.wprober.callsTo(addrA)
	g := h.request("m")
	h.granted(g) // now a request is in flight
	h.advance(60 * time.Second)
	if got := h.wprober.callsTo(addrA); got != n {
		t.Fatalf("probed %d more times with a request in flight", got-n)
	}
	if ha := h.nodeHealth("a"); ha.Channels.Probe != ChanUnknown {
		t.Fatalf("probe channel %s, want unknown while a request runs", ha.Channels.Probe)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeRunsWithARequestInFlightWhenSwitchedOn(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.Defaults.WorkerProbeDuringInference = true
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	g := h.ready("m") // not released: a request is in flight
	if h.inst("m").inFlight != 1 {
		t.Fatalf("in flight = %d", h.inst("m").inFlight)
	}
	n := h.wprober.callsTo(addrA)
	h.advance(35 * time.Second)
	if got := h.wprober.callsTo(addrA); got-n < 3 {
		t.Fatalf("probed %d times in 35 s with the switch on, want every 10 s", got-n)
	}
	h.release(g)
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeResumesWhenTheRequestEnds(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	g := h.ready("m")
	h.advance(60 * time.Second)
	if got := h.wprober.callsTo(addrA); got != 0 {
		t.Fatalf("probed %d times with a request in flight", got)
	}
	h.release(g)
	h.advance(time.Second)
	if got := h.wprober.callsTo(addrA); got == 0 {
		t.Fatal("no probe after the request ended")
	}
	h.wantHealth("a", HealthOK)
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_NeverProbesAWorkerNoInstanceUses(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000), ps5("c", 6, 15000), hostNode(8000))
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	h.release(h.ready("m"))
	h.advance(60 * time.Second)
	if got := h.wprober.callsTo("192.0.2.6:50052"); got != 0 {
		t.Fatalf("unused worker c probed %d times", got)
	}
	if h.nodeHealth("c") != nil || h.nodeHealth("host-1") != nil {
		t.Fatal("an unused or local node has a health object")
	}
	if h.wprober.callsTo(addrA) == 0 {
		t.Fatal("worker a not probed")
	}
	// Once the instance is gone, nothing is probed any more.
	h.step(evUnload{profile: "m", force: true})
	n := h.wprober.callsTo(addrA)
	h.advance(60 * time.Second)
	if got := h.wprober.callsTo(addrA); got != n {
		t.Fatalf("probed a %d more times after the unload", got-n)
	}
	if h.nodeHealth("a") != nil {
		t.Fatal("health still reported with no instance")
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_OneSilentChannelIsSuspect(t *testing.T) {
	h := idlePair(t)
	h.wprober.setDown(addrA, true)
	h.advance(35 * time.Second) // three failed probes, at 10, 20 and 30 s
	got := h.wantHealth("a", HealthSuspect)
	if got.Channels.Probe != ChanSilent || got.Channels.Heartbeat != ChanOK || got.Channels.Upload != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	h.wantHealth("b", HealthOK)
	if h.logs.find("worker hung") != nil {
		t.Fatal("hung logged for one silent channel")
	}
	if h.c.quarantined("a") {
		t.Fatal("a suspect worker was quarantined")
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_TwoFailedProbesAreNotSilent(t *testing.T) {
	h := idlePair(t)
	h.wprober.setDown(addrA, true)
	h.advance(15 * time.Second) // probes at 10 and 20 are not both in yet; at most two failures
	if got := h.nodeHealth("a"); got.Channels.Probe == ChanSilent {
		t.Fatalf("probe silent after fewer than 3 failures: %+v", got)
	}
	h.wprober.setDown(addrA, false)
	h.advance(60 * time.Second)
	h.wantHealth("a", HealthOK)
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
//
// The incident: the machine stops reporting to the fleet manager and its port
// stops answering, while its container is still "running" and the model is
// loaded and idle.
func TestWorkerHealth_HeartbeatAndProbeSilentIsHung(t *testing.T) {
	h := idlePair(t)
	h.wprober.setDown(addrA, true) // probes fail at 10, 20, 30 s: silent from 30 s
	h.advance(10 * time.Second)
	h.view.modify("a", func(n *core.Node) { n.Online = false }) // heartbeat silent from 40 s
	h.viewChanged()
	h.advance(29 * time.Second)
	h.wantHealth("a", HealthSuspect)
	if h.logs.find("worker hung") != nil {
		t.Fatal("hung before the second channel was silent")
	}
	h.advance(2 * time.Second)

	recs := h.logs.find("worker hung")
	if len(recs) != 1 || recs[0].Level.String() != "ERROR" {
		t.Fatalf("worker hung records: %+v", recs)
	}
	r := recs[0].Attrs
	if r["node"] != core.NodeID("a") || r["addr"] != nil || r["instances"] != "m" ||
		!strings.Contains(r["silent"].(string), "heartbeat=") || !strings.Contains(r["silent"].(string), "probe=") {
		t.Fatalf("attrs %v", r)
	}
	if !h.c.quarantined("a") || h.c.quarantined("b") {
		t.Fatal("node a must be quarantined and b not")
	}
	if len(h.logs.find("node quarantined", "node", "a")) != 1 {
		t.Fatalf("quarantine log %+v", h.logs.find("node quarantined"))
	}
	evs := h.healthEvents()
	found := false
	for _, e := range evs {
		if e.Node == "a" && e.Health != nil && e.Health.State == HealthHung {
			found = true
		}
	}
	if !found {
		t.Fatalf("no hung workerHealth event in %v", evs)
	}
	h.advance(5 * time.Minute)
	if n := len(h.logs.find("worker hung")); n != 1 {
		t.Fatalf("worker hung logged %d times", n)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_StaleFleetViewDoesNotMakeTheHeartbeatSilent(t *testing.T) {
	h := idlePair(t)
	h.view.stale()
	h.advance(61 * time.Second) // the view is stale now
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(5 * time.Minute)
	got := h.nodeHealth("a")
	if got.Channels.Heartbeat != ChanUnknown || got.State != HealthOK {
		t.Fatalf("a = %+v, want heartbeat unknown and state ok", got)
	}
	if _, silent := got.SilentForS["heartbeat"]; silent {
		t.Fatal("heartbeat reported silent on a stale view")
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeOnlyIsHungAfterThreeTimesTheSilence(t *testing.T) {
	h := idlePair(t)
	h.view.stale() // the heartbeat is unknown from 60 s on
	h.wprober.setDown(addrA, true)
	h.advance(100 * time.Second) // probe silent since about 30 s: 70 s of silence
	h.wantHealth("a", HealthSuspect)
	if h.logs.find("worker hung") != nil {
		t.Fatal("hung too early")
	}
	h.advance(25 * time.Second) // 95 s of silence, above 3 x 30 s
	got := h.wantHealth("a", HealthHung)
	if got.Channels.Heartbeat != ChanUnknown || got.Channels.Probe != ChanSilent {
		t.Fatalf("channels %+v", got.Channels)
	}
	if len(h.logs.find("worker hung")) != 1 || !h.c.quarantined("a") {
		t.Fatal("not logged once and quarantined")
	}
	h.wantState("m", "ready") // hung does not stop anything
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeAloneIsOnlySuspectWhileTheViewIsLive(t *testing.T) {
	h := idlePair(t)
	h.wprober.setDown(addrA, true)
	h.advance(10 * time.Minute)
	h.wantHealth("a", HealthSuspect)
	h.wantState("m", "ready")
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_RecoveryNeedsEveryKnownChannelHealthy(t *testing.T) {
	h := idlePair(t)
	h.view.stale()
	h.wprober.setDown(addrA, true)
	h.advance(130 * time.Second)
	h.wantHealth("a", HealthHung)

	h.view.fresh() // the heartbeat is known and ok again, the probe is still silent
	h.advance(time.Second)
	h.wantHealth("a", HealthHung)
	if len(h.logs.find("worker recovered")) != 0 {
		t.Fatal("recovered while the probe is silent")
	}

	h.wprober.setDown(addrA, false)
	h.advance(10 * time.Second)
	got := h.wantHealth("a", HealthOK)
	if got.Channels.Probe != ChanOK || got.Channels.Heartbeat != ChanOK || len(got.SilentForS) != 0 {
		t.Fatalf("after recovery %+v", got)
	}
	recs := h.logs.find("worker recovered", "node", "a")
	if len(recs) != 1 || recs[0].Level.String() != "INFO" || recs[0].Attrs["hung_for"] == nil {
		t.Fatalf("recovered records %+v", recs)
	}
	last := h.healthEvents()
	if e := last[len(last)-1]; e.Node != "a" || e.Health == nil || e.Health.State != HealthOK {
		t.Fatalf("last event %+v", e)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
//
// The default: the connect probe never runs and its channel is always unknown,
// while the rest of the feature stays on.
func TestWorkerHealth_ProbeOffByDefaultOtherChannelsStayOn(t *testing.T) {
	if got := config.DefaultDefaults().WorkerProbeInterval; got != 0 {
		t.Fatalf("default worker_probe_interval = %v, want 0", got)
	}
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	h.release(h.ready("m"))
	h.wprober.setDown(addrA, true)
	h.advance(10 * time.Minute)
	if a, b := h.wprober.callsTo(addrA), h.wprober.callsTo(addrB); a+b != 0 {
		t.Fatalf("probed %d+%d times with the probe off", a, b)
	}
	got := h.wantHealth("a", HealthOK)
	if got.Channels.Probe != ChanUnknown || got.Channels.Heartbeat != ChanOK {
		t.Fatalf("channels %+v, want probe unknown and heartbeat ok", got.Channels)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeOffUploadChannelStillWorks(t *testing.T) {
	h, _ := stallHarness(t)
	h.cfg.Defaults.WorkerProbeInterval = 0
	sentAt(h, 5*mib, 0)
	h.advance(32 * time.Second)
	got := h.wantHealth("a", HealthSuspect)
	if got.Channels.Upload != ChanSilent || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	if a, b := h.wprober.callsTo(addrA), h.wprober.callsTo(addrB); a+b != 0 {
		t.Fatalf("probed %d+%d times with the probe off", a, b)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
//
// With the probe off, an idle loaded model on a worker whose node stops
// reporting: suspect from the heartbeat alone, hung after 3 x worker_silence.
// Node loss (30 s) kills the instance and drops the health object, so the rule
// is only reachable when 4 x worker_silence is below it: silence 5 s here.
func TestWorkerHealth_HeartbeatAloneIsSuspectThenHungWithProbeOff(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	h.release(h.ready("m"))
	h.view.modify("a", func(n *core.Node) { n.Online = false }) // heartbeat silent from 5 s
	h.viewChanged()
	h.advance(4 * time.Second)
	h.wantHealth("a", HealthOK)
	h.advance(2 * time.Second)
	got := h.wantHealth("a", HealthSuspect)
	if got.Channels.Heartbeat != ChanSilent || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	h.advance(12 * time.Second) // 11 s of heartbeat silence, below 3 x 5 s
	h.wantHealth("a", HealthSuspect)
	if h.logs.find("worker hung") != nil || h.c.quarantined("a") {
		t.Fatal("hung before 3 x worker_silence")
	}
	h.advance(3 * time.Second) // ...and above it now
	got = h.wantHealth("a", HealthHung)
	if got.Channels.Heartbeat != ChanSilent || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	if len(h.logs.find("worker hung")) != 1 || !h.c.quarantined("a") || h.c.quarantined("b") {
		t.Fatal("not logged once and quarantined (a only)")
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
//
// The heartbeat-alone rule needs no channel known ok: with the probe enabled
// and answering, a silent heartbeat stays suspect.
func TestWorkerHealth_HeartbeatAloneStaysSuspectWhileTheProbeIsOk(t *testing.T) {
	h := idlePair(t)
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(25 * time.Second) // 20 s silent, above 3 x 5 s, still before node loss
	got := h.wantHealth("a", HealthSuspect)
	if got.Channels.Probe != ChanOK {
		t.Fatalf("channels %+v", got.Channels)
	}
}

// Left: the nodes a script places have no worker address, so no worker of a script is watched (script.go); only a lost node has a health state (rules_losthung_test.go).
func TestWorkerHealth_ProbeResultIsAnEventNotAnInlineCall(t *testing.T) {
	// The core never connects itself: it emits an effect and takes the result
	// as an event. With the probes held, nothing is decided.
	h := idlePair(t)
	h.holdWorkerProbes = true
	h.wprober.setDown(addrA, true)
	h.advance(60 * time.Second)
	if len(h.wprobes) == 0 {
		t.Fatal("no effWorkerProbe emitted")
	}
	if len(h.wprobes) > 2 {
		t.Fatalf("%d probes emitted while the first of a worker is still pending", len(h.wprobes))
	}
	h.wantHealth("a", HealthOK)
}

// ---- from runner_test.go ----

// Left: a script's load has no measured upload.
//
// The real loop reads the byte count off the event loop and folds the
// result back in: a loading remote instance becomes "measured".
func TestScheduler_LoadProgressIsMeasuredThroughTheRunner(t *testing.T) {
	f := startScheduler(t, []core.Node{ps5("a", 2, 15000)}, llamaP("upload", 8000))
	f.launcher.autoHealthy = false
	f.launcher.sent = 400_000_000
	if err := f.s.Load(ctxT(t), "upload"); err != nil {
		t.Fatal(err)
	}
	var in InstanceStatus
	waitFor(t, func() bool {
		f.clk.Advance(time.Second)
		st, err := f.s.Status(ctxT(t))
		if err != nil || len(st.Instances) != 1 {
			return false
		}
		in = st.Instances[0]
		return in.LoadProgressSource != nil && *in.LoadProgressSource == "measured"
	})
	if in.LoadBytesSent == nil || *in.LoadBytesSent != 400_000_000 {
		t.Fatalf("load_bytes_sent = %v", in.LoadBytesSent)
	}
	if r := f.s.Running(); len(r) != 1 || r[0].LoadProgress == nil {
		t.Fatalf("running %+v", r)
	}
}

// ---- from scenarios_test.go ----

// Left: with agents a node missing from the view ends its instances at once; the 30 s are the fleet feed's.
func TestScenario_FeedReconnectsWithEmptyView_WhileLoadedAndQueued(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("big", 12000)
	h.llama("m", 8000)
	h.llama("pair", 25000)
	gb := h.ready("big")
	gm := h.ready("m")
	wp := h.request("pair")
	h.advance(61 * time.Second)
	h.wantClaim("pair", "a", "b")
	// The fleet console restarts: the stream reconnects with nobody in it.
	saved := h.view.Nodes()
	for _, n := range saved {
		h.view.remove(n.ID)
	}
	h.view.reconnect()
	h.viewChanged()
	h.noClaim("pair") // claimed nodes are not in the view: not eligible
	h.wantState("big", "ready")
	h.wantState("m", "ready")
	h.granted(h.request("big")) // loaded instances keep serving
	h.advance(20 * time.Second)
	h.view.set(saved...) // nodes report again within 30 s
	h.viewChanged()
	h.advance(time.Minute)
	h.wantState("big", "draining")
	h.wantState("m", "draining")
	h.pending(wp)
	_, _ = gb, gm
}

// Left: as above.
func TestScenario_FeedReconnectsEmpty_NodesNeverReturn_InstancesKilled(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.ready("m")
	h.view.remove("a")
	h.view.reconnect()
	h.viewChanged()
	h.advance(29 * time.Second)
	h.wantState("m", "ready")
	h.advance(time.Second)
	h.wantState("m", "absent")
}

// Left: a script never places over the scheduler's own machine and a node together.
func TestScenario_CommandProfileOnLocalEvictsIdleLLMIncludingLocal(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 9000), hostNode(8000))
	h.llama("llm", 13000) // a pool of the PS5 and the host machine
	h.command("whisper", 5400)
	h.release(h.ready("llm"))
	h.wantNodes("llm", "a", "host-1")
	ww := h.request("whisper")
	h.advance(30 * time.Second) // hold passes; llm is idle: stopped
	h.wantState("llm", "absent")
	h.wantClaim("whisper", "host-1")
	h.advance(2 * time.Second) // the host machine settles (2 s)
	h.wantState("whisper", "starting")
	h.wantNodes("whisper", "host-1")
	h.healthy("whisper")
	h.granted(ww)
	// The PS5 was released but not claimed.
	if ns := h.c.nodes["a"]; ns.claim != "" || ns.holder != "" {
		t.Fatalf("a: %+v", ns)
	}
}

// ---- from script_test.go ----

// ---- from script_local_test.go ----

// Left: the machine's budget shared with a built-in host (two script roles there: TestLocalRole_TwoInstancesShareTheMachineBesideLlama; never fits: TestLocalRole_NeverFitsTheMachine).
//
// A kind llama host: server load and a script role there count against
// each other: one sum for the machine.
func TestLocalRole_SharesTheBudgetWithLlamaHosts(t *testing.T) {
	h := budgetFleet(t, 15400)
	sv := &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"ps5-4": {Name: "ps5-4", Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}}}
	h.c.view = sv
	h.cfg.Defaults.Membership = "agents"
	h.c.agents = true
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.local = locAllowed()
	h.viewChanged()
	h.memAvailable(15400) // budget 14,200
	h.scripted("s", serverShaped("ps5-4", 9000))
	g := h.localUp("s", "ps5-4")
	h.release(g)
	h.advance(2 * time.Minute)
	h.memAvailable(15400)
	// gemma-4-12b may hold 12,288: with the role's 9,000 that is over 14,200,
	// and the idle script instance is unloaded first
	r := h.c.dryPlan(gemmaA)
	if r.HostRoom == nil || r.HostRoom.HeldMiB != 9000 || r.Action != PlanEvict || len(r.Victims) != 1 || r.Victims[0].Profile != "s" {
		t.Fatalf("llama beside a role: %s %+v %+v", r.Action, r.Victims, r.HostRoom)
	}
	// and the other way: a role that does not fit beside an idle llama host
	h2 := localHarness(t, 15400)
	h2.cfg.Defaults.CountHostMemory = true
	h2.scripted("big", serverShaped("a", 40000))
	if r := h2.scriptReport("big"); r.Action != PlanReject || !strings.Contains(r.Reason, "can never fit the scheduler's own machine") ||
		!strings.Contains(r.Reason, "the role needs 40,000 MiB (ram_mib)") {
		t.Fatalf("never fits: %s %q", r.Action, r.Reason)
	}
}

// ---- from scriptplace_test.go ----

// Left: compares with the built-in path itself (its decisions, kept: TestFleetPlaceDecisions).
func TestFleetPlaceMatchesGo(t *testing.T) {
	compared, refusedAlike := 0, map[string]int{}
	for _, v := range placeVariants {
		// an idle instance, past its hold, that may be evicted: on b, or on
		// four of the five consoles (a request that fits the free nodes at a
		// worse tier is placed there, as Go places it, not by evicting)
		for _, withInstance := range [][]string{nil, {"b"}, {"a", "b", "c", "g"}} {
			h := newHarness(t)
			placeFleet(h)
			v.set(h)
			profiles := placeProfiles(h)
			if withInstance != nil {
				h.llama("old", 9000, func(p *core.Profile) { p.ForceNodes = withInstance })
				h.release(h.ready("old"))
				h.advance(time.Minute)
			}
			h.viewChanged()
			for _, p := range profiles {
				for _, evict := range []bool{false, true} {
					want := goPlace(h.c, p, evict)
					in := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
					got, err := in.place(scriptPlaceOf(h.c, p, evict))
					where := fmt.Sprintf("%s | instance %v | %s | evict %v", v.name, withInstance, p.Name, evict)
					if err != nil {
						t.Fatalf("%s: %v", where, err)
					}
					if !reflect.DeepEqual(decision(got), decision(want)) {
						t.Errorf("%s:\n script %+v\n go     %+v", where, got, want)
					}
					compared++
					if !want.OK {
						refusedAlike[want.Reason]++
					}
				}
			}
		}
	}
	t.Logf("%d placements compared, refusals alike %v", compared, refusedAlike)
	// what the fixture gives: fewer means cases vanished
	if compared < 200 || refusedAlike[script.PlaceExceedsCapacity] == 0 || refusedAlike[script.PlaceForcedUnavailable] == 0 || refusedAlike[script.PlaceNoFit] == 0 {
		t.Fatalf("%d compared, refusals %v: the differential lost cases", compared, refusedAlike)
	}
}

// ---- from scriptwait_test.go ----

// Left: compares with the built-in path itself (its actions, kept: TestScriptWaitActions).
//
// The action a plan check reports for a Go-placed profile and for its
// script twin (fleet.place, wait on no_fit) is the same on idle and busy
// fleets: start, evict, queue (wait) or reject (review N1: no_fit used to
// leave the script only fail, a 503, where Go queues).
func TestScriptWaitMatchesGoActions(t *testing.T) {
	fleets := []struct {
		name string
		set  func(h *harness)
	}{
		{"idle", func(*harness) {}},
		{"busy-b", func(h *harness) { h.ready("old") }}, // in flight: never evicted
		{"held-b", func(h *harness) { h.release(h.ready("old")) }},
		{"evictable-b", func(h *harness) { h.release(h.ready("old")); h.advance(time.Minute) }},
		{"busy-b-and-a", func(h *harness) { h.ready("old"); h.ready("old2") }},
	}
	// Named skips: the Go path holds these to per-node projected rows (the
	// reservation gate), which a twin cannot see before R6's rows and the
	// gate retry (backlog R7.9).
	// One more: Go refuses a forced node absent from the view for a
	// minute; a script's facts do not say how long a node has been absent.
	skip := map[string]string{"evicts": "the reservation gate's projected rows (R7.9)",
		"evictable-b/forced-missing": "how long a node has been absent is not in the script's facts"}
	compared, skipped, actions := 0, 0, map[PlanAction]int{}
	for _, f := range fleets {
		for _, evict := range []bool{false, true} {
			h := newHarness(t)
			placeFleet(h)
			profiles := append(placeProfiles(h), h.llama("on-b", 9000, func(p *core.Profile) { p.ForceNodes = []string{"b"} }))
			h.llama("old", 9000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
			h.llama("old2", 9000, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
			h.viewChanged()
			f.set(h)
			for _, p := range profiles {
				if skip[p.Name] != "" || skip[f.name+"/"+p.Name] != "" {
					skipped++
					continue
				}
				if !evict && len(p.ForceNodes) > 0 {
					continue // a forced Go profile always may evict
				}
				want := h.c.dryPlan(p.Name)
				twin := h.scripted("twin-"+p.Name, placedScript(placeCall(scriptPlaceOf(h.c, p, evict))))
				nodes := h.c.scriptNodes()
				plan, err := script.Run(context.Background(), twin.Script, scriptRequest(twin),
					runHost{nodes: nodes, shared: testScriptHost, place: h.c.scriptPlaceInput(twin, 0, nodes)}, script.Limits{})
				got := h.c.scriptDryPlan(twin, &plan, err, 0)
				goAction := want.Action
				if !evict && goAction == PlanEvict {
					goAction = PlanQueue // the twin may not evict: it waits for the node
				}
				if got.Action != goAction {
					t.Errorf("%s | evict %v | %s: go %s (%s), script %s (%s)", f.name, evict, p.Name, goAction, want.Reason, got.Action, got.Reason)
				}
				compared++
				actions[got.Action]++
			}
		}
	}
	t.Logf("%d compared, %d skipped by name: %v", compared, skipped, actions)
	if compared != 99 || skipped != 12 || actions[PlanStart] == 0 || actions[PlanQueue] == 0 || actions[PlanReject] == 0 || actions[PlanEvict] == 0 {
		t.Fatalf("actions %v: want start, evict, queue and reject among them", actions)
	}
}

// ---- from snapshot_test.go ----

// Left: device rows of a load log are the built-in engine's.
func TestStatus_LoadLogMatchedToNodesByEndpoint(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 9000), ps5("b", 4, 9000), hostNode(8000))
	h.llama("m", 20000)
	h.request("m")
	ch := h.child("m")
	ch.load = engine.LoadStats{Devices: []engine.DeviceMem{
		{Name: "RPC0[192.0.2.4:50052]", ModelMiB: 4000, KVMiB: 500, ComputeMiB: 300},
		{Name: "RPC0[192.0.2.2:50052]", ModelMiB: 3000, KVMiB: 400, ComputeMiB: 200},
		{Name: "CUDA0", ModelMiB: 2000, KVMiB: 100, ComputeMiB: 100},
		{Name: "CPU", Host: true, ModelMiB: 300},
	}}
	st := h.c.statusDoc()
	if len(st.Instances) != 1 {
		t.Fatalf("instances %+v", st.Instances)
	}
	in := st.Instances[0]
	byID := map[core.NodeID]PlacedNodeStatus{}
	for _, n := range in.Nodes {
		byID[n.ID] = n
	}
	if m := byID["b"].Memory; len(m) != 1 || m[0].TotalMiB != 4800 {
		t.Fatalf("b memory %+v", m)
	}
	if m := byID["a"].Memory; len(m) != 1 || m[0].TotalMiB != 3600 {
		t.Fatalf("a memory %+v", m)
	}
	if m := byID["host-1"].Memory; len(m) != 1 || m[0].Name != "CUDA0" {
		t.Fatalf("host-1 memory %+v", m)
	}
	if len(in.HostMemory) != 1 || in.DeviceTotalMiB != 4800+3600+2200 {
		t.Fatalf("host %+v total %v", in.HostMemory, in.DeviceTotalMiB)
	}
}

// Left: a script's command keeps its port placeholder (TestRunning_NoFakePortBeforeTheStart).
//
// An instance still in pre-flight has no port yet: /running must not show a
// fake "--port 0". A llama command is shown without the port flag (the hub
// still finds --rpc and --ctx-size); a kind: command line is not shown.
func TestRunning_PreflightCmdHasNoFakePort(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), hostNode(8000))
	h.llama("m", 8000)
	h.command("whisper", 2000)
	h.autoProbe, h.autoStart = false, false
	h.request("m")
	h.request("whisper")
	got := h.c.runningList()
	if len(got) != 2 {
		t.Fatalf("running %+v", got)
	}
	for _, r := range got {
		if strings.Contains(r.Cmd, "--port") || strings.Contains(r.Cmd, " 0 ") {
			t.Errorf("%s: cmd shows a fake port: %q", r.Profile, r.Cmd)
		}
	}
	if m := got[0]; m.Profile != "m" || !strings.Contains(m.Cmd, "--rpc 192.0.2.2:50052") || !strings.Contains(m.Cmd, "--ctx-size 4096") {
		t.Errorf("llama pre-flight cmd %q", m.Cmd)
	}
	if got[1].Cmd != "" {
		t.Errorf("whisper pre-flight cmd %q, want empty", got[1].Cmd)
	}
}

// ---- from unpausepending_test.go ----

// Left: fleet.place does not say why a node was left out, and a script's wait does not promise a start within 2 s (the rule for a named node: TestPlan_UnpausePendingOfANamedNodeIsSaid).
//
// Finding A: a plan that queues only because the node it needs was just
// unpaused (its agent is told with the next heartbeat) says so, and that it
// starts within about 2 s. The action stays queue; placement is unchanged.
func TestPlan_UnpausePendingSaysStartsSoon(t *testing.T) {
	h := newHarness(t)
	a, b := ps5("ps5-a", 1, 9000), ps5("ps5-b", 2, 13000)
	a.Paused = true                         // paused: takes no load
	b.Paused, b.UnpausePending = true, true // unpaused, the agent not told yet
	h.nodes(a, b)
	h.llama("m", 10000) // fits ps5-b only
	h.llama("f", 6000, func(p *core.Profile) { p.ForceNodes = []string{"ps5-b"} })
	h.viewChanged()

	r := h.c.dryPlan("m")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "unpause pending") || !strings.Contains(r.Reason, "ps5-b") ||
		!strings.Contains(r.Reason, "starts within about 2 s") {
		t.Fatalf("auto: %s %q", r.Action, r.Reason)
	}
	r = h.c.dryPlan("f")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "unpause pending") || !strings.Contains(r.Reason, "starts within about 2 s") {
		t.Fatalf("forced: %s %q", r.Action, r.Reason)
	}

	// Only a plain pause in the way: no such promise.
	b.UnpausePending = false
	h.nodes(a, b)
	h.viewChanged()
	if r := h.c.dryPlan("m"); strings.Contains(r.Reason, "unpause pending") || strings.Contains(r.Reason, "2 s") {
		t.Fatalf("paused: %s %q", r.Action, r.Reason)
	}

	// Once the agent is told the plan starts, on the same node.
	b.Paused = false
	h.nodes(a, b)
	h.viewChanged()
	if r := h.c.dryPlan("m"); r.Action != PlanStart || len(r.Placement) != 1 || r.Placement[0].ID != "ps5-b" {
		t.Fatalf("after: %s %+v", r.Action, r.Placement)
	}
}

// ---- from zonefacts_test.go ----

// Left: the shares are the built-in split (roles: TestZone_ServingNodeIsTheHostAndTheRestHelp).
func TestZone_HostOnNodeRoleAndShareFromTheSplit(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000), ps5("c", 5, 15000))
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL, p.Host, p.Parallel = []string{"a", "b", "c"}, []int{40, 35, 25}, ptrDur(0), core.HostNode, 4
	})
	w := h.request("m")
	h.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"b": "l-b", "c": "l-c"}})
	h.healthy("m")
	h.release(h.granted(w))
	in := instOf(t, h.c.statusDoc(), "m")
	if in.Host != HostOnNode || in.HostNode != "a" || in.Parallel != 4 {
		t.Fatalf("host %q %q parallel %d", in.Host, in.HostNode, in.Parallel)
	}
	want := map[core.NodeID]struct {
		role  string
		share float64
	}{"a": {RoleHost, .40}, "b": {RoleHelper, .35}, "c": {RoleHelper, .25}}
	for _, m := range in.Nodes {
		if w := want[m.ID]; m.Role != w.role || math.Abs(m.Share-w.share) > 1e-9 {
			t.Fatalf("member %s: %s %v, want %s %v", m.ID, m.Role, m.Share, w.role, w.share)
		}
	}
	sharesAddUp(t, in)
}

// Left: a script's nodes are never the scheduler's own machine.
func TestZone_ServerHostWithItsOwnGPUIsTheHost(t *testing.T) {
	h := newHarness(t).nodes(hostNode(8000), ps5("a", 2, 15000))
	h.llama("m", 8000, func(p *core.Profile) { p.ForceNodes, p.TensorSplit = []string{"host-1", "a"}, []int{1, 3} })
	h.ready("m")
	in := instOf(t, h.c.statusDoc(), "m")
	if in.Host != HostServer || in.HostNode != "" || in.Parallel != 1 {
		t.Fatalf("host %q %q parallel %d", in.Host, in.HostNode, in.Parallel)
	}
	for _, m := range in.Nodes {
		switch {
		case m.ID == "host-1" && (m.Role != RoleHost || m.Share != .25):
			t.Fatalf("local %+v", m)
		case m.ID == "a" && (m.Role != RoleHelper || m.Share != .75):
			t.Fatalf("a %+v", m)
		}
	}
	sharesAddUp(t, in)
}

// Left: the scheduler's machine hosts for built-in profiles only.
func TestZone_ServerHostWithRemoteWorkersOnlyHasHelpersByBudget(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 9000))
	h.llama("m", 16000)
	h.ready("m")
	in := instOf(t, h.c.statusDoc(), "m")
	// The scheduler's machine hosts with no layers: not a placed member.
	if in.Host != HostServer || len(in.Nodes) != 2 {
		t.Fatalf("%+v", in)
	}
	for _, m := range in.Nodes {
		if m.Role != RoleHelper || m.Share <= 0 {
			t.Fatalf("member %+v", m)
		}
	}
	sharesAddUp(t, in)
	// The share is the budget split the child was given, in 32 steps.
	a, b := in.Nodes[0], in.Nodes[1]
	if got, want := a.Share, float64(a.BudgetMiB)/float64(a.BudgetMiB+b.BudgetMiB); math.Abs(got-want) > 1.0/llama.SplitSteps {
		t.Fatalf("share %v, budget fraction %v", got, want)
	}
}

// Left: scripts have no pre-flight probe (another cause: TestZone_SetAsideWhenTheAgentIsUnreachable).
func TestZone_SetAsideAfterAFailedPreflightNamesTheLoad(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.prober.fail["192.0.2.2:50052"] = probeFail("192.0.2.2:50052")
	h.request("m")
	st := h.c.statusDoc()
	if len(st.Quarantines) != 1 {
		t.Fatalf("quarantines %+v", st.Quarantines)
	}
	q := st.Quarantines[0]
	if q.Node != "a" || q.Reason != SetAsidePreflight || q.Profile != "m" || !q.Since.Equal(h.clk.Now()) ||
		q.Until.Sub(q.Since) != 30*time.Second || q.Level != 1 || q.Message != probeFail("192.0.2.2:50052").Error() {
		t.Fatalf("quarantine %+v", q)
	}
	if n := st.View.Nodes[0]; n.QuarantineReason != SetAsidePreflight || !n.Quarantined.Equal(q.Until) {
		t.Fatalf("node %+v", n)
	}
	// Once it ends the node shows no reason.
	delete(h.prober.fail, "192.0.2.2:50052")
	h.advance(31 * time.Second)
	if n := h.c.statusDoc().View.Nodes[0]; n.QuarantineReason != "" {
		t.Fatalf("reason after the end: %+v", n)
	}
}

// twoBigBuiltin is twoBig on built-in profiles.
func twoBigBuiltin(t *testing.T) *harness {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("big", 12000)
	h.llama("other", 12000)
	return h
}

// occupiedHarnessBuiltin is occupiedHarness on built-in profiles.
func occupiedHarnessBuiltin(t *testing.T, forced bool) (*harness, *grant) {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 3000))
	h.llama("small", 4000, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.llama("m", 9000, func(p *core.Profile) {
		if forced {
			p.ForceNodes = []string{"a"}
		}
	})
	h.viewChanged()
	g := h.ready("small")
	h.view.modify("a", func(n *core.Node) { n.FreeMiB -= 4000 })
	h.viewChanged()
	return h, g
}

// oneOccupiedBuiltin is oneOccupied on built-in profiles.
func oneOccupiedBuiltin(t *testing.T, h *harness, outcome string) history.Event {
	t.Helper()
	ev := occupiedEvents(h)
	if len(ev) != 1 {
		t.Fatalf("%d occupiedOnly events, want 1: %+v", len(ev), ev)
	}
	e := ev[0]
	if e.Profile != "m" || e.Severity != history.Info || e.Data["outcome"] != outcome ||
		fmt.Sprint(e.Data["occupied_nodes"]) != "[a]" || fmt.Sprint(e.Data["occupants"]) != "[small]" {
		t.Fatalf("event %+v, want m on a held by small, outcome %s", e, outcome)
	}
	if _, ok := e.Data["began"].(int64); !ok {
		t.Fatalf("began %T %v", e.Data["began"], e.Data["began"])
	}
	return e
}

// hostHarnessWith is hostHarnessWith on built-in profiles.
func hostHarnessWith(t *testing.T, nodes []string, split []int) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000), ps5("c", 5, 15000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL, p.Host = nodes, split, ptrDur(0), core.HostNode
	})
	return h
}

// workersUpAll is workersUpAll on built-in profiles.
func (h *harness) workersUpAll() {
	h.t.Helper()
	l := h.lastLaunch()
	ids := map[core.NodeID]string{}
	for _, w := range l.spec.Workers {
		ids[w.Node] = "l-" + string(w.Node)
	}
	h.step(evWorkersLaunched{iid: l.spec.IID, res: WorkerResult{LaunchIDs: ids}})
}

// forcedPairCase is forcedPairCase on built-in profiles.
func forcedPairCase(need int) func(t *testing.T) *harness {
	return func(t *testing.T) *harness {
		h := newHarness(t).nodes(psNode("a", 2, 12643), psNode("b", 4, 12643))
		liveTight(h)
		h.llama("x", 4000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
		h.viewChanged()
		h.release(h.ready("x"))
		h.view.modify("b", func(n *core.Node) { n.FreeMiB = n.TotalMiB - 4500 })
		h.advance(time.Minute)
		unloadLagging(h, "fleet")
		h.llama("two", 0, func(p *core.Profile) {
			p.ForceNodes, p.TensorSplit, p.LoadTimeout = []string{"a", "b"}, []int{1, 1}, time.Hour
		})
		h.needs["two"] = NeedInfo{Need: placer.Measured(2 * need), FileBytes: 20 << 30}
		h.request("two")
		h.drain()
		return h
	}
}

// staleCase is staleCase on built-in profiles.
func staleCase(t *testing.T) *harness {
	h := newHarness(t).nodes(psNode("a", 2, 12400), psNode("b", 2, 12400))
	h.cfg.Defaults.PlacementUsesReserved = true
	h.llama("v", 8000)
	h.llama("m", 20000)
	h.release(h.ready("v"))
	h.advance(time.Minute)
	vn := h.nodesOf("v")[0]
	other := core.NodeID("a")
	if vn == other {
		other = "b"
	}
	h.c.ns(other).heldChanged = h.c.now
	h.view.modify(vn, func(n *core.Node) { n.FreeMiB -= 8000 })
	h.view.modify(other, func(n *core.Node) { n.FreeAvgMiB, n.FreeAvgKnown = 800, true })
	h.viewChanged()
	h.request("m")
	h.drain()
	return h
}

// hostCase is hostCase on built-in profiles.
func hostCase(t *testing.T) *harness {
	h := budgetFleet(t, 24000)
	h.c.needs.(modelCkpts).by["gemma-c"] = gemmaCell
	h.llama("gemma-c", 12000, func(p *core.Profile) { p.ForceNodes, p.Parallel = []string{"ps5-1"}, 2 })
	h.viewChanged()
	loadIdle(h, gemmaA, 24000)
	h.ready(qwen)
	h.request("gemma-c")
	h.drain()
	return h
}

// agentsHarness is agentsHarness on built-in profiles.
func agentsHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000), laptop("b", 7000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	return h
}

// setLoad is setLoad on built-in profiles.
func setLoad(h *harness, profile string, devs ...engine.DeviceMem) {
	h.child(profile).load = engine.LoadStats{Devices: devs}
}

// rpcDev is rpcDev on built-in profiles.
func rpcDev(addr string, model, kv, compute float64) engine.DeviceMem {
	return engine.DeviceMem{Name: "RPC0[" + addr + "]", ModelMiB: model, KVMiB: kv, ComputeMiB: compute}
}

// argValue is argValue on built-in profiles.
func argValue(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// estHarness is estHarness on built-in profiles.
func estHarness(t *testing.T, est int) *harness {
	h := newHarness(t).nodes(psNode("a", 2, 12000))
	h.cfg.Defaults.DeviceOverheadMiB = 0
	h.llama("m", 0, func(p *core.Profile) { p.LoadTimeout = time.Hour })
	h.needs["m"] = NeedInfo{Need: placer.Estimated(est), FileBytes: 1 << 30}
	return h
}

// forcedThree is forcedThree on built-in profiles.
func forcedThree(t *testing.T, mode string, need, cBudget int) *harness {
	h := newHarness(t).nodes(psNode("a", 2, 12400), psNode("b", 4, 12400), psNode("c", 6, cBudget))
	h.cfg.Defaults.ForcedFitCheck = mode
	h.llama("f", 0, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.LoadTimeout = []string{"a", "b", "c"}, []int{33, 33, 34}, time.Hour
	})
	h.needs["f"] = NeedInfo{Need: placer.Measured(need), FileBytes: 1 << 30}
	return h
}

// lostHarnessBuiltin is lostHarness on built-in profiles.
func lostHarnessBuiltin(t *testing.T, rec func(*harness)) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.Defaults.WorkerProbeInterval = 0 // the real default
	h.cfg.Fleet.URL = testFleetURL
	if rec != nil {
		rec(h)
	}
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	h.release(h.ready("m"))
	h.wantState("m", "ready")
	return h
}

// wordingHarness is wordingHarness on built-in profiles.
func wordingHarness(t *testing.T, agents bool) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	if agents {
		h.cfg.Defaults.Membership = config.MembershipAgents
		h.cfg.Defaults.WorkerProbeInterval = 0
		h.c.agents = true
	}
	return h
}

// unknownFigureBuiltin is unknownFigureHarness on built-in profiles.
func unknownFigureBuiltin(t *testing.T, aFree int) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 13000), laptop("b", 7000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	h.llama("qwen", 3000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
	h.llama("dev", 6000, func(p *core.Profile) { p.ForceNodes, p.TensorSplit = []string{"a", "b"}, []int{1, 1} })
	w := h.request("qwen")
	h.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"b": "l-b"}})
	h.healthy("qwen")
	h.release(h.granted(w))
	h.view.modify("a", func(n *core.Node) { n.FreeUnknown, n.FreeMiB = true, aFree })
	h.view.modify("b", func(n *core.Node) { n.FreeMiB = 4000 })
	h.viewChanged()
	h.advance(31 * time.Second)
	h.wantState("qwen", "ready")
	return h
}

// fitFirstFleet is fitFirstFleet on built-in profiles.
func fitFirstFleet(t *testing.T, mode string, devNeed int) *harness {
	t.Helper()
	h := newHarness(t).nodes(dedicatedPS5("a", 2, 13000))
	h.cfg.Defaults.ForcedFitCheck = mode
	h.llama("qwen", 3000, func(p *core.Profile) { p.TTL = ptrDur(time.Hour) })
	h.llama("dev", devNeed, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.release(h.ready("qwen"))
	h.view.modify("a", func(n *core.Node) { n.FreeMiB = 10000 })
	h.viewChanged()
	h.advance(11 * time.Minute) // past min_hold and the pre-flight override
	if ns := h.c.nodes["a"]; ns.ovUntil.After(h.clk.Now()) {
		t.Fatalf("pre-flight override still in force")
	}
	h.wantState("qwen", "ready")
	return h
}

// forcedProfileBuiltin is forcedProfile on built-in profiles.
func forcedProfileBuiltin(h *harness, names ...string) {
	h.llama("f", 8000, func(p *core.Profile) { p.ForceNodes = names })
}

// idlePair is idlePair on built-in profiles.
func idlePair(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes, p.TensorSplit, p.TTL = []string{"a", "b"}, []int{1, 1}, ptrDur(0)
	})
	h.release(h.ready("m"))
	h.wantState("m", "ready")
	return h
}

// reloadConsole is reloadConsole on built-in profiles.
func reloadConsole(t *testing.T, fileDir bool, fileGB, modelGB float64) *harness {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 13000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.cfg.Defaults.WorkerModelDir = fileDir
	h.c.agents = true
	h.view.modify("a", func(n *core.Node) { n.SystemMiB, n.WatchdogFloorMiB = gbMiB(14), 1000 })
	h.viewChanged()
	h.llama("m", gbMiB(modelGB))
	h.needs["m"] = NeedInfo{Need: placer.Measured(gbMiB(modelGB)), FileBytes: int64(fileGB * 1e9)}
	return h
}

// wantStates is wantStates on built-in profiles.
func wantStates(t *testing.T, r *LoadReport, want ...string) {
	t.Helper()
	var got []string
	for _, w := range r.Workers {
		got = append(got, w.State)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("worker states %v, want %v", got, want)
	}
}

// loadingHarness is loadingHarness on built-in profiles.
func loadingHarness(t *testing.T, fileBytes int64) *harness {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: fileBytes}
	h.request("m")
	h.wantState("m", "starting")
	return h
}

// twoWorkers is twoWorkers on built-in profiles.
func twoWorkers(t *testing.T, fileBytes int64, split ...int) *harness {
	t.Helper()
	if split == nil {
		split = []int{1, 1}
	}
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("m", 8000, func(p *core.Profile) {
		p.ForceNodes = []string{"a", "b"}
		p.TensorSplit = split
	})
	h.needs["m"] = NeedInfo{Need: placer.Measured(8000), FileBytes: fileBytes}
	h.request("m")
	h.wantState("m", "starting")
	if got := h.inst("m").peers; len(got) != 2 {
		t.Fatalf("peers = %v", got)
	}
	return h
}

// llamaP is llamaP on built-in profiles.
func llamaP(name string, needs int, mod ...func(*core.Profile)) *core.Profile {
	p := &core.Profile{Name: name, Kind: core.KindLlama, Model: name + ".gguf", Ctx: 4096, Parallel: 1, NeedsMiB: needs}
	for _, m := range mod {
		m(p)
	}
	return p
}

// wantGateRefusal is wantGateRefusal on built-in profiles.
func wantGateRefusal(t *testing.T, h *harness, w *waiter, profile string) {
	t.Helper()
	e := h.failed(w, http.StatusServiceUnavailable, ReasonSameBuild)
	if !strings.Contains(e.Message, gateText) || !strings.Contains(e.Message, "profile "+profile) || e.RetryAfter != 0 {
		t.Fatalf("refusal %+v", e)
	}
}

// llamaUp is llamaUp on built-in profiles.
func (h *harness) llamaUp(name string, nodes ...core.NodeID) *grant {
	h.t.Helper()
	w := h.request(name)
	ids := map[core.NodeID]string{}
	for _, n := range nodes {
		ids[n] = "l-" + string(n)
	}
	h.step(evWorkersLaunched{iid: h.lastLaunch().spec.IID, res: WorkerResult{LaunchIDs: ids}})
	h.healthy(name)
	return h.granted(w)
}

// placeProfiles is placeProfiles on built-in profiles.
func placeProfiles(h *harness) []*core.Profile {
	return []*core.Profile{
		h.llama("single", 5000),
		h.llama("pair", 20000),
		h.llama("triple", 30000),
		h.llama("four", 42000),
		h.llama("evicts", 48000),
		h.llama("capped", 30000, func(p *core.Profile) { p.MaxNodes = 2 }),
		h.llama("huge", 200000),
		h.llama("gpus", 9000, func(p *core.Profile) { p.AllowTiers = []int{2} }),
		h.llama("consoles", 22000, func(p *core.Profile) { p.AllowTiers = []int{1} }),
		h.llama("forced", 9000, func(p *core.Profile) { p.ForceNodes, p.TensorSplit = []string{"c", "a", "d"}, []int{5, 3, 2} }),
		h.llama("forced-one", 4000, func(p *core.Profile) { p.ForceNodes = []string{"f"} }),
		h.llama("forced-missing", 4000, func(p *core.Profile) { p.ForceNodes = []string{"a", "nowhere"} }),
	}
}

// goPlace is goPlace on built-in profiles.
func goPlace(c *schedCore, p *core.Profile, evict bool) script.PlaceResult {
	conv := &placeInput{}
	if len(p.ForceNodes) == 0 {
		if err := c.capacity(p); err != nil {
			return conv.refusal(err)
		}
	}
	req, _, err := c.request(p)
	if err != nil {
		panic(err)
	}
	// as a plan (dryPlan): the free nodes first (gatedPlace), evictions
	// only when they give no placement (evictPlan)
	var victims []string
	pl, err := placer.Place(req, c.freeCandidates(p))
	if err != nil && evict {
		res, perr := placer.Plan(req, c.freeCandidates(p), c.evictables(p, 0))
		pl, victims, err = res.Placement, res.Victims, perr
	}
	if err != nil {
		return conv.refusal(err)
	}
	out := script.PlaceResult{OK: true, Victims: append([]string{}, victims...), Missing: []string{},
		NeedMiB: int64(req.Need.MiB), RequiredMiB: int64(req.Need.WithMargin()), MaxNodes: req.MaxNodes}
	for _, pn := range pl.Nodes {
		out.Nodes = append(out.Nodes, script.PlacedNode{ID: string(pn.ID), BudgetMiB: int64(pn.BudgetMiB), SplitMiB: int64(pn.SplitMiB)})
	}
	return out
}

// scriptPlaceOf is scriptPlaceOf on built-in profiles.
func scriptPlaceOf(c *schedCore, p *core.Profile, evict bool) script.PlaceRequest {
	d := c.cfg.Defaults
	req := script.PlaceRequest{NeedMiB: int64(p.NeedsMiB), Evict: evict, MinShareMiB: int64(d.MinShareMiB)}
	for _, t := range p.AllowTiers {
		req.Tiers = append(req.Tiers, strconv.Itoa(t))
	}
	if len(p.ForceNodes) > 0 {
		req.Nodes = p.ForceNodes
		return req
	}
	req.ReserveMiB, req.PreferLastLoaded = int64(c.fillReserveMiB(p)), p.Model
	req.MaxNodes = max(d.MaxPool, 1)
	if p.MaxNodes > 0 && p.MaxNodes < req.MaxNodes {
		req.MaxNodes = p.MaxNodes
	}
	return req
}

// decision is decision on built-in profiles.
func decision(r script.PlaceResult) script.PlaceResult {
	r.Message, r.MaxNodes = "", 0
	return r
}

// builtinAndHelpers is builtinAndHelpers on built-in profiles.
func builtinAndHelpers(t *testing.T) *harness {
	t.Helper()
	h := loopTight(t)
	caps := []string{agentproto.CapGenericLaunch}
	h.c.view = &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"a": {Name: "a", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 15000},
		"b": {Name: "b", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 13000},
	}}
	h.c.putProjection(h.keyedRow("loop", loopFits))
	return h
}

// noPlanBuiltinCase is noPlanCase on built-in profiles.
func noPlanBuiltinCase(t *testing.T) *harness {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.llama("v", 8000, func(p *core.Profile) { p.ForceNodes = []string{"a"} })
	h.llama("busy", 8000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
	h.llama("m", 20000)
	h.release(h.ready("v"))
	h.ready("busy")
	h.advance(time.Minute)
	h.request("m")
	h.drain()
	return h
}

// Left: the reservation gate, the just-released wait and the stale average
// decide on built-in need figures, and the host's conversation memory is
// the built-in planner's; the no-plan text here is its own (on a script:
// TestEvictHeld_NoPlanKeepsItsDecisionAndRecordsItsRule; the other paths:
// heldCases, on command profiles).
func TestEvictHeld_BuiltinPathsKeepTheirDecisionAndRecordTheirRule(t *testing.T) {
	checkHeldCases(t, []heldCase{
		{"no plan", "m", "v", heldNoPlan,
			[]string{"eviction held back: it does not fit even with every evictable model unloaded (v): placer: need 20000 MiB"}, noPlanBuiltinCase},
		{"reservation gate", "two", "x", heldGate,
			[]string{"eviction held back: evicting x (idle 1m10s) was refused by the reservation gate: memory reservation: short by ", " MiB on a even without the margin"}, forcedPairCase(9000)},
		{"just released", "two", "x", heldJustReleased,
			[]string{"eviction held back: evicting x (idle 1m10s) waits for the next figures of a: something of ours just left there and the figure may still show it"}, forcedPairCase(3000)},
		{"average stale", "m", "v", heldAverageStale,
			[]string{"eviction held back: evicting v (idle 1m0s) waits until the average free figure of its zones counts again after a release (at most free_average_window, 30s)"}, staleCase},
		{"host memory", "gemma-c", gemmaA, heldHostMemory,
			[]string{"eviction held back: evicting " + gemmaA + " (idle 2m0s) would not leave room for its conversation memory on the machine that hosts it; ", "this model may hold up to 22,528 MiB of conversation memory there"}, hostCase},
	})
}

// Left: the history types only built-in profiles or fleet membership make
// (the others: TestHistory_EveryTypeHasAnExample). It runs after the tests
// above, which collect them.
func TestHistory_EveryBuiltinTypeHasAnExample(t *testing.T) {
	for _, w := range []string{history.TLoadStalled, history.TRecoveryRequest, history.TRecoveryResponse, history.TRecoveryOutcome,
		history.TRecoveryStopped, history.TPreflightFailed, history.TLearnedNeed, history.TNeedsMiBTooLow} {
		if _, ok := examples[w]; !ok {
			t.Errorf("no example for %s (run the whole file: examples are collected by the tests above)", w)
		}
	}
}

// placeVariants are the settings the differential runs under.
var placeVariants = []struct {
	name string
	set  func(h *harness)
}{
	{"defaults", func(*harness) {}},
	{"tolerance", func(h *harness) { h.cfg.Defaults.PlacementToleranceMiB = 256 }},
	{"margins", func(h *harness) {
		h.cfg.Defaults.MarginMeasuredMiB, h.cfg.Defaults.FillReserveKiBPerToken = 400, 64
		h.cfg.Defaults.PlacementToleranceMiB = 256
	}},
	{"max-pool-3-min-share", func(h *harness) { h.cfg.Defaults.MaxPool, h.cfg.Defaults.MinShareMiB = 3, 8000 }},
	{"no-auto-b", func(h *harness) { h.cfg.NoAutoNodes = []string{"b"} }},
}
