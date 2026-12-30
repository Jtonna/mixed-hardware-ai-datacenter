package scheduler

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

// Tests that stay on built-in profiles because their rule cannot be said on
// a script profile (each says why). This whole file goes with the built-in
// planner; nothing outside it uses it.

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
