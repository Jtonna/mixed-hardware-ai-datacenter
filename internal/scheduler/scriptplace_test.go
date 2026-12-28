package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// fleet.place against the Go path: for a kind: llama profile, the script
// request that says the same need (its needs_mib, its fill reserve, its
// force_nodes, tensor_split, max_nodes and allow_tiers) must get exactly
// the node set, order, budgets, steady split, victims and refusal that the
// Go path's placer call gets (capacity, then Place or Plan, state.go
// request), under the settings that change the placer's answer.

// placeFleet is five consoles and two discrete GPUs, no scheduler machine.
func placeFleet(h *harness) {
	gpu := func(id string, n, free int) core.Node {
		l := laptop(id, free)
		l.Addr = fmt.Sprintf("192.0.2.%d:50052", n)
		return l
	}
	h.nodes(ps5("a", 11, 13580), ps5("b", 12, 13590), ps5("c", 13, 12000), ps5("e", 14, 9000), ps5("g", 15, 13600),
		gpu("d", 21, 7000), gpu("f", 22, 6500))
	placeAgents(h)
}

// placeAgents gives every node of the view an agent (scriptNodes lists
// only agent nodes, and fleet.place places only on those).
func placeAgents(h *harness) *scriptView {
	sv := &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{}}
	for _, n := range h.view.Nodes() {
		sv.facts[n.ID] = EngineNodeFacts{Name: n.Hostname, Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}}
	}
	h.c.view = sv
	return sv
}

// placeProfiles are the llama profiles of the differential.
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

// goPlace is the Go path's placer answer for p, as fleet.place reports it.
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

// scriptPlaceOf is the fleet.place request that says what p says, as the
// llama library will pass it: the engine's tuned figures (max_pool,
// min_share_mib) are the library's parameters, the fleet's rules are
// core's. The profiles' needs are measured (needs_mib), so no per-node
// cost is passed (a measured need contains it). A forced placement takes
// its nodes, tiers and min_share_mib (a forced node outside them is
// missing): it has no fit check and keeps the order given.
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

// decision is a result without its words: the message and the cap it
// names differ by design (core names the script's max_nodes, the Go path
// max_pool or the profile's), the decision does not.
func decision(r script.PlaceResult) script.PlaceResult {
	r.Message, r.MaxNodes = "", 0
	return r
}

// The differential must see the features it claims to compare: a steady
// split under the tolerance, victims when an instance may be evicted, and
// a forced placement.
func TestFleetPlaceCoversSplitsAndVictims(t *testing.T) {
	h := newHarness(t)
	placeFleet(h)
	h.cfg.Defaults.PlacementToleranceMiB = 256
	ps := placeProfiles(h)
	h.llama("old", 9000, func(p *core.Profile) { p.ForceNodes = []string{"b"} })
	h.release(h.ready("old"))
	h.advance(time.Minute)
	h.viewChanged()
	steady, victims, forced := false, false, false
	for _, p := range ps {
		got, err := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes()).place(scriptPlaceOf(h.c, p, true))
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range got.Nodes {
			steady = steady || n.SplitMiB > 0
		}
		victims = victims || len(got.Victims) > 0
		forced = forced || (p.Name == "forced" && got.OK && len(got.Nodes) == 3)
	}
	if !steady || !victims || !forced {
		t.Fatalf("steady split %v, victims %v, forced %v: want all", steady, victims, forced)
	}
}

// The scheduler's machine is never a candidate, even when the Go path
// would place a llama load there.
func TestFleetPlaceNeverTheLocalNode(t *testing.T) {
	h := newHarness(t)
	h.nodes(hostNode(7800), laptop("d", 3000))
	placeAgents(h)
	p := h.llama("m", 6000)
	h.viewChanged()
	if want := goPlace(h.c, p, true); !want.OK || want.Nodes[0].ID != "host-1" {
		t.Fatalf("fixture: Go places %+v, want the local node", want)
	}
	got, err := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes()).place(scriptPlaceOf(h.c, p, true))
	if err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Reason != script.PlaceNoFit {
		t.Fatalf("fleet.place %+v: want no_fit (only d, 2800 MiB live, is a candidate)", got)
	}
	got, _ = h.c.scriptPlaceInput(p, 0, h.c.scriptNodes()).place(script.PlaceRequest{NeedMiB: 6000, Nodes: []string{"host-1"}})
	if got.OK || got.Reason != script.PlaceForcedUnavailable {
		t.Fatalf("forced on the local node: %+v, want forced_unavailable", got)
	}
}

// Same facts, same request: same answer, whatever the order the facts were
// copied in.
func TestFleetPlaceDeterministic(t *testing.T) {
	h := newHarness(t)
	placeFleet(h)
	h.cfg.Defaults.PlacementToleranceMiB = 256
	ps := placeProfiles(h)
	h.viewChanged()
	rng := rand.New(rand.NewSource(7))
	for _, p := range ps {
		in := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
		req := scriptPlaceOf(h.c, p, true)
		first, _ := in.place(req)
		for i := 0; i < 20; i++ {
			rng.Shuffle(len(in.free), func(a, b int) { in.free[a], in.free[b] = in.free[b], in.free[a] })
			rng.Shuffle(len(in.capacity), func(a, b int) { in.capacity[a], in.capacity[b] = in.capacity[b], in.capacity[a] })
			got, _ := in.place(req)
			if !reflect.DeepEqual(got, first) {
				t.Fatalf("%s: shuffled facts gave %+v, first %+v", p.Name, got, first)
			}
		}
	}
}

// The request's own settings: an estimate takes its margin and the device
// cost; exclude leaves nodes out; tiers that are not a priority are refused.
func TestFleetPlaceRequestRules(t *testing.T) {
	h := newHarness(t)
	placeFleet(h)
	h.viewChanged()
	p := h.llama("x", 1)
	in := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
	est := int64(50)
	r, err := in.request(script.PlaceRequest{NeedMiB: 10000, MarginPermille: &est, PerNodeMiB: 300})
	if err != nil || r.Need.Measured || r.Need.WithMargin() != 10500 || r.DeviceOverheadMiB != 300 {
		t.Fatalf("request %+v %v", r, err)
	}
	got, _ := in.place(script.PlaceRequest{NeedMiB: 5000, Exclude: []string{"a", "b", "c", "e", "g", "d"}})
	if !got.OK || len(got.Nodes) != 1 || got.Nodes[0].ID != "f" {
		t.Fatalf("exclude: %+v", got)
	}
	if _, err := in.place(script.PlaceRequest{NeedMiB: 1, Tiers: []string{"gpu"}}); err == nil {
		t.Fatal("tier gpu: want an error")
	}
	// a host name resolves case-insensitively, as force_nodes does
	got, _ = in.place(script.PlaceRequest{NeedMiB: 1, Nodes: []string{"A"}})
	if !got.OK || got.Nodes[0].ID != "a" {
		t.Fatalf("forced A: %+v", got)
	}
}

// A script profile that places with fleet.place loads on the nodes it got:
// the queue's run carries the copied facts (effScriptRun.place).
func TestScript_FleetPlaceLoadsWhereThePlacerSays(t *testing.T) {
	h, _ := scriptHarness(t)
	src := `
def plan(req, fleet):
    e = engine("fake")
    p = fleet.place(5000, evict = False)
    if not p.ok:
        fail(p.reason + ": " + p.message)
    n = p.nodes[0]
    r = role(n.node, e, program = "serve", args = ["--port", PORT], needs = mem(device_mib = 5000), name = "serve")
    return plan([r], api = "chat", ready_timeout_s = 120)
`
	h.scripted("s", src)
	w := h.request("s")
	// a (shared, budget 15000 - headroom) and d (6800): the placer takes
	// the smallest single node that fits in the best tier, a
	if g := h.lastGeneric(); g.Node != "a" {
		t.Fatalf("launched on %s, want a", g.Node)
	}
	h.healthy("s")
	h.release(h.granted(w))
	// a need no node holds is the placer's refusal, as the script says it
	h.scripted("t", `
def plan(req, fleet):
    p = fleet.place(90000)
    fail(p.reason)
`)
	if e := h.failed(h.request("t"), http.StatusServiceUnavailable, ReasonScriptRefused); !strings.Contains(e.Message, ": exceeds_capacity") {
		t.Fatalf("refusal %q", e.Message)
	}
}

// A need table by node count is the placer's ByCount: the same answer as
// the placer given that table, and a different one from the flat need.
func TestFleetPlaceNeedTable(t *testing.T) {
	h := newHarness(t)
	placeFleet(h)
	h.viewChanged()
	p := h.llama("x", 1)
	in := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
	table := script.PlaceRequest{NeedMiB: 26000, ByCount: []int64{0, 12000, 26000}, MaxNodes: 4}
	r, err := in.request(table)
	if err != nil || len(r.ByCount) != 3 || r.ByCount[1].Need != placer.Measured(12000) || r.Need != placer.Measured(26000) {
		t.Fatalf("request %+v %v", r, err)
	}
	var free []placer.Candidate
	for _, pc := range in.free {
		free = append(free, pc.cd)
	}
	pl, err := placer.Place(r, free)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := in.place(table)
	if !got.OK || len(got.Nodes) != len(pl.Nodes) || got.Nodes[0].ID != string(pl.Nodes[0].ID) {
		t.Fatalf("table: %+v, placer %+v", got, pl)
	}
	flat, _ := in.place(script.PlaceRequest{NeedMiB: 26000, MaxNodes: 4})
	if len(got.Nodes) != 1 || len(flat.Nodes) < 2 {
		t.Fatalf("table %+v, flat %+v: want 1 node and 2 or more", got.Nodes, flat.Nodes)
	}
}

// FuzzFleetPlaceNeverOverplaces: whatever the figures, an automatic
// placement that comes back ok holds the need: its budgets together reach
// the need (and an estimate's raised need), and a single node is never given
// more than its budget. Out-of-bound figures are refused, never wrapped
// (review M1: 2**62 with a margin of 1000 came back ok on an 8000 MiB node).
func FuzzFleetPlaceNeverOverplaces(f *testing.F) {
	f.Add(int64(1)<<62, int64(1000), int64(0), int64(0), int64(0), uint8(0))
	f.Add(int64(10_000_000_000_000_000), int64(50), int64(0), int64(0), int64(0), uint8(0))
	f.Add(int64(20000), int64(-1), int64(0), int64(256), int64(1024), uint8(0))
	f.Add(int64(9000), int64(50), int64(128), int64(0), int64(1024), uint8(1))
	f.Add(int64(13600), int64(-1), int64(1)<<40, int64(1)<<40, int64(0), uint8(2))
	f.Add(int64(-5), int64(1)<<61, int64(-1), int64(0), int64(0), uint8(9))
	h := newHarness(f)
	placeFleet(h)
	p := h.llama("fuzz", 1)
	h.viewChanged()
	in := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
	f.Fuzz(func(t *testing.T, need, margin, perNode, reserve, minShare int64, count uint8) {
		req := script.PlaceRequest{NeedMiB: need, PerNodeMiB: perNode, ReserveMiB: reserve, MinShareMiB: minShare, Evict: true}
		if margin >= 0 {
			req.MarginPermille = &margin
		}
		if count > 0 {
			req.MinNodes, req.MaxNodes = int(count), int(count)
		}
		in.calls = 0 // one call per run, as far as the call cap goes
		res, err := in.place(req)
		if req.Check() != nil {
			if err == nil {
				t.Fatalf("%+v: out of bounds, answered %+v", req, res)
			}
			return
		}
		if err != nil || !res.OK {
			return
		}
		sum := int64(0)
		for _, n := range res.Nodes {
			sum += n.BudgetMiB
		}
		raised := need
		if req.MarginPermille != nil {
			raised = need + need*margin/1000
		}
		if sum < raised || len(res.Nodes) == 1 && res.Nodes[0].BudgetMiB < raised {
			t.Fatalf("%+v: placed %d MiB of need %d (raised %d) on %+v", req, sum, need, raised, res.Nodes)
		}
	})
}

// fleet.place answers only nodes the script sees (review M2: a probe got
// node "a", which had no agent facts, with node=None, while the visible
// "d" fitted). A forced name the script does not see is missing; a node
// without an agent still counts in the capacity check, as in Go.
func TestFleetPlaceOnlyNodesTheScriptSees(t *testing.T) {
	h := newHarness(t)
	placeFleet(h)
	sv := h.c.view.(*scriptView)
	delete(sv.facts, "g") // the largest free node, 12600 MiB
	p := h.llama("x", 1)
	h.viewChanged()
	nodes := h.c.scriptNodes()
	for _, f := range nodes {
		if f.ID == "g" {
			t.Fatal("scriptNodes lists g, which has no agent")
		}
	}
	in := h.c.scriptPlaceInput(p, 0, nodes)
	got, err := in.place(script.PlaceRequest{NeedMiB: 12590})
	if err != nil || !got.OK || len(got.Nodes) != 1 || got.Nodes[0].ID != "b" {
		t.Fatalf("12590 MiB: %+v %v, want b alone (g is not the script's)", got, err)
	}
	for _, need := range []int64{1000, 20000, 40000} {
		got, _ := in.place(script.PlaceRequest{NeedMiB: need, Evict: true})
		for _, n := range got.Nodes {
			if n.ID == "g" {
				t.Fatalf("need %d placed on g: %+v", need, got)
			}
		}
	}
	got, _ = in.place(script.PlaceRequest{NeedMiB: 1000, Nodes: []string{"g"}})
	if got.OK || got.Reason != script.PlaceForcedUnavailable || len(got.Missing) != 1 || got.Missing[0] != "g" {
		t.Fatalf("forced g: %+v", got)
	}
}

// The review's M3 probe: margin_measured_mib 400, the script places 13600
// MiB on a at budget 14000 (margin met), and a loses 300 MiB while the
// script runs. The role's own need (13600) still fits a's 13700, but the
// placement no longer meets the margin fleet.place held it to: the plan does
// not launch, the script runs again, and the new plan is what starts.
func TestScript_FleetPlaceRefitsAtStart(t *testing.T) {
	h, sv := scriptHarness(t)
	h.cfg.Defaults.MarginMeasuredMiB, h.cfg.Defaults.MarginRefuses = 400, true // the margin counts (tight.go)
	src := `
def plan(req, fleet):
    e = engine("fake")
    p = fleet.place(13600, max_nodes = 1, evict = False)
    if not p.ok:
        fail(p.reason + ": " + p.message)
    r = role(p.nodes[0].node, e, program = "serve", args = ["--port", PORT], needs = mem(device_mib = 13600), name = "serve")
    return plan([r], api = "chat", ready_timeout_s = 120)
`
	h.scripted("s", src)
	h.viewChanged()
	if n, _ := h.c.node("a"); h.c.liveBudget("a", n) != 14000 {
		t.Fatalf("fixture: a's live budget %d, want 14000", h.c.liveBudget("a", n))
	}
	h.holdScripts = true
	h.request("s")
	if len(h.heldScripts) != 1 {
		t.Fatalf("held %d runs", len(h.heldScripts))
	}
	run := h.heldScripts[0]
	if pc := run.place.placed; len(pc) != 0 {
		t.Fatalf("placed before the run: %+v", pc)
	}
	h.holdScripts, h.heldScripts = false, nil
	// a loses 300 MiB while the script runs
	a := h.viewNode("a")
	a.FreeMiB -= 300
	f := sv.facts["a"]
	f.MemAvailableMiB -= 300
	sv.facts["a"] = f
	h.view.set(a, h.viewNode("d"))
	h.holdScripts = true // the second run, on the facts of now, is held too
	h.step(h.runScript(run))
	if len(h.generics) != 0 {
		t.Fatalf("launched %s on the old placement", h.lastGeneric().Node)
	}
	e := h.c.entries["s"]
	if e == nil || !strings.Contains(e.held.text, "no longer holds its need") {
		t.Fatalf("entry %+v: want it waiting on the re-fit", e)
	}
	h.viewChanged() // the next queue pass
	if len(h.heldScripts) != 1 {
		t.Fatalf("%d runs after the re-fit, want the script run again", len(h.heldScripts))
	}
	// the new run sees a at 13700: 13600 with the 400 margin no longer
	// fits there, and the script says so
	h.holdScripts = false
	ev := h.runScript(h.heldScripts[0])
	if pl := ev.(evScriptPlanned); pl.err == nil || !strings.Contains(pl.err.Error(), "no_fit") {
		t.Fatalf("second run: %+v, want the placer's no_fit", pl)
	}
}

// worstFleet is a fleet where the pool search does the most work: n equal
// shared-memory nodes and a need only pool of 8 holds, so every set of
// fewer is tried first and every 8-set is a candidate (C(n, 8)).
func worstFleet(h *harness, n int) *placeInput {
	var ns []core.Node
	for i := range n {
		ns = append(ns, ps5(fmt.Sprintf("n%02d", i), 100+i, 11000)) // budget 10000
	}
	h.nodes(ns...)
	placeAgents(h)
	p := h.llama("worst", 1)
	h.viewChanged()
	return h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
}

// A worst-case call ends at the script's deadline with a clear error, and
// a script run that makes it ends as a timeout (review N2: one call took
// 2.75 s at 24 nodes with pool 8 and did not finish at 32).
func TestFleetPlaceStopsAtTheDeadline(t *testing.T) {
	h := newHarness(t)
	in := worstFleet(h, 40)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	_, err := in.placeContext(ctx, script.PlaceRequest{NeedMiB: 79999, MaxNodes: 8})
	if took := time.Since(t0); err == nil || !strings.Contains(err.Error(), "search was stopped") || took > 2*time.Second {
		t.Fatalf("after %s: %v, want the search stopped near 100ms", took, err)
	}
	src := `
def plan(req, fleet):
    fleet.place(79999, max_nodes = 8)
    fail("not reached")
`
	in = worstFleet(newHarness(t), 40)
	t0 = time.Now()
	_, err = script.Run(context.Background(), src, script.Request{Profile: "w"}, runHost{nodes: nil, shared: testScriptHost, place: in},
		script.Limits{Timeout: 200 * time.Millisecond})
	var se *script.Error
	if took := time.Since(t0); !errors.As(err, &se) || se.Kind != script.KindTimeout || took > 3*time.Second {
		t.Fatalf("after %s: %v, want a timeout", took, err)
	}
	// the pool is capped: max_nodes above it is refused, and none passed
	// is the cap
	if _, err := in.place(script.PlaceRequest{NeedMiB: 1, MaxNodes: script.MaxPlacePool + 1}); err == nil {
		t.Fatal("max_nodes above the cap: no error")
	}
	if r, _ := in.request(script.PlaceRequest{NeedMiB: 1}); r.Limit() != script.MaxPlacePool {
		t.Fatalf("no max_nodes: limit %d, want %d", r.Limit(), script.MaxPlacePool)
	}
	// and the calls of one run are capped
	in.calls = script.MaxPlaceCalls
	if _, err := in.place(script.PlaceRequest{NeedMiB: 1}); err == nil || !strings.Contains(err.Error(), "calls in one run") {
		t.Fatalf("call %d: %v", script.MaxPlaceCalls+1, err)
	}
}

// BenchmarkFleetPlaceWorstCase: one fleet.place call over worstFleet, by
// fleet size, at the pool cap (8). Run with -bench FleetPlaceWorst.
func BenchmarkFleetPlaceWorstCase(b *testing.B) {
	for _, n := range []int{8, 16, 24} {
		b.Run(fmt.Sprintf("nodes-%d", n), func(b *testing.B) {
			in := worstFleet(newHarness(b), n)
			for b.Loop() {
				in.calls = 0
				if _, err := in.place(script.PlaceRequest{NeedMiB: 79999, MaxNodes: 8}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
