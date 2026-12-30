package scheduler

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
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
	h.mustHaveAttrs(h.mustLog("pre-flight ok", "node", "a"), "duration", "addr")
	cs := h.mustLog("child started", "profile", "m", "port", 5801, "pid", 6801)
	if !strings.Contains(cs.Attrs["cmd"].(string), "--rpc 192.0.2.2:50052") {
		t.Errorf("cmd = %v", cs.Attrs["cmd"])
	}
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

// Left: the reservation gate, the just-released wait and the stale average
// decide on built-in need figures, and the host's conversation memory is
// the built-in planner's (the other paths: heldCases, on command profiles).
func TestEvictHeld_BuiltinPathsKeepTheirDecisionAndRecordTheirRule(t *testing.T) {
	checkHeldCases(t, []heldCase{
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
