package scheduler

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Script roles on the scheduler's own machine (R4, locallaunch.go): the
// serving role of a host: server-shaped plan runs there without taking its
// holder slot, any number at once, fitted by the machine's memory budget.

func init() {
	testScriptHost.engines["loc/b1"] = script.Engine{Name: "loc", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string][]string{"scheduler-test": {"server"}, "linux-x86_64": {"rpc"}}}
}

// locStore is an engine store holding loc/b1 with a file for the
// scheduler's platform (only Get and List are used).
type locStore struct{ enginestore.Store }

var locPkg = enginestore.Package{Ref: enginestore.Ref{Engine: "loc", Build: "b1"}, Runtime: agentproto.RuntimeProgram,
	Platforms: map[string][]enginestore.File{"scheduler-test": {{Path: "server", SHA256: strings.Repeat("ab", 32), Size: 1, Mode: "0755"}}}}

func (locStore) Get(r enginestore.Ref) (enginestore.Package, bool) { return locPkg, r == locPkg.Ref }
func (locStore) List() []enginestore.Package                       { return []enginestore.Package{locPkg} }

// locAllowed is a local launcher whose allowlist pins loc/b1 as locStore
// holds it.
func locAllowed() *LocalLaunch {
	d := enginestore.BuildDigest(locPkg)
	return &LocalLaunch{Platform: "scheduler-test", Engines: locStore{}, Allowed: map[enginestore.Ref]string{locPkg.Ref: "sha256:" + d}}
}

// localHarness: scriptHarness plus the scheduler's machine host-1 (the
// local node) allowed to run loc/b1, with mem MiB available of 32,000 (0:
// unread). The budget there is mem - 1,000 (watchdog_floor_mib) - 200
// (host-1's headroom).
func localHarness(t *testing.T, mem int) *harness {
	t.Helper()
	h, sv := scriptHarness(t)
	h.view.set(append(h.view.Nodes(), hostNode(0))...)
	h.cfg.Defaults.WatchdogFloorMiB = 1000
	sv.facts["host-1"] = EngineNodeFacts{Name: "host-1", Platform: "linux-x86_64"} // its own agent, never a script node
	h.c.local = locAllowed()
	h.viewChanged()
	if mem > 0 {
		h.memAvailable(mem)
	}
	return h
}

// serverShaped is a host: server-shaped plan: an rpc worker on node, the
// serving llama-server-like role on the scheduler's machine with ram MiB.
func serverShaped(node string, ram int) string {
	return `
def plan(req, fleet):
    e = engine("loc")
    w = role("` + node + `", e, program = "rpc", name = "w1", args = ["--host", BIND, "--port", PORT],
             needs = mem(device_mib = 2000, ram_mib = 100))
    h = role(fleet.local(), e, program = "server", name = "host", serves = True,
             args = ["--host", BIND, "--port", PORT, "--rpc", addr("w1"), "--api-key-file", KEYFILE],
             needs = mem(ram_mib = ` + itoa(ram) + `))
    return plan([w, h], api = "chat")
`
}

// scriptReport is the plan report of script profile name: its script run
// on the live facts, judged on the core (Scheduler.scriptPlanReport).
func (h *harness) scriptReport(name string) PlanReport {
	h.t.Helper()
	p := h.cfg.Profiles[name]
	plan, err := script.Run(context.Background(), p.Script, scriptRequestOf(p, h.cfg), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{})
	if err != nil {
		return h.c.scriptDryPlan(p, nil, err, 0)
	}
	return h.c.scriptDryPlan(p, &plan, nil, 0)
}

// localUp loads profile on worker node: the worker reports up, the serving
// role starts on the scheduler's machine, is healthy, and the lease is
// returned.
func (h *harness) localUp(profile string, node core.NodeID) *grant {
	h.t.Helper()
	w := h.request(profile)
	h.rolesUp(map[core.NodeID]string{node: "192.0.2.9:50101"})
	g := h.lastGeneric()
	if !g.Local || g.Node != "host-1" || g.Role != "host" {
		h.t.Fatalf("serving launch %+v", g)
	}
	h.healthy(profile)
	return h.granted(w)
}

func TestLocalRole_TwoInstancesShareTheMachineBesideLlama(t *testing.T) {
	h := localHarness(t, 20000)
	h.scripted("s1", serverShaped("a", 3000))
	h.scripted("s2", serverShaped("d", 3000))
	g1 := h.localUp("s1", "a")
	g := h.lastGeneric()
	if g.Spec.Program != "server" || g.Spec.ExpectRAMMiB != 3000 || g.Spec.ExpectMiB != 0 ||
		strings.Join(g.Spec.Args, " ") != "--host {bind} --port {port} --rpc 192.0.2.9:50101 --api-key-file {keyfile}" {
		t.Fatalf("serving launch %+v", g.Spec)
	}
	g2 := h.localUp("s2", "d")
	h.wantState("s1", "ready")
	h.wantState("s2", "ready")
	if hd := h.c.ns("host-1").holder; hd != "" {
		t.Fatalf("the scheduler's machine is held by %q", hd)
	}
	if h.c.ns("a").holder != "s1" || h.c.ns("d").holder != "s2" {
		t.Fatalf("workers a=%q d=%q", h.c.ns("a").holder, h.c.ns("d").holder)
	}
	ln := h.c.leaseNodesOf(h.inst("s1"))
	if len(ln) != 2 || ln[0].ID != "host-1" || ln[0].Role != RoleHost || ln[1].ID != "a" || ln[1].Role != RoleHelper {
		t.Fatalf("lease nodes %+v", ln)
	}
	if v := h.c.instScriptView(h.inst("s1")); v == nil || len(v.Roles) != 2 {
		t.Fatalf("view %+v", v)
	}
	// a local serving role is reported as kind llama host: server is: host
	// "server", no host node, the machine in no placement entry
	if r := h.scriptReport("s2"); r.Host != "server" || r.HostNode != "" || r.Action != PlanServe {
		t.Fatalf("plan of a loaded one: %s %q %q", r.Action, r.Host, r.HostNode)
	}
	// both count in the machine's budget: 18,800 - 2 x 3,000
	room := h.c.localRoom("x", 0, nil)
	if !room.Known || room.BudgetMiB != 18800 || room.HeldMiB != 6000 || len(room.Held) != 2 || len(room.Conservative) != 2 {
		t.Fatalf("room %+v", room)
	}
	// resident memory read: what a role has resident is gone from MemAvailable already
	h.memProcs(20000, 32000, map[string]int{"s1": 2500, "s2": 4000})
	if room := h.c.localRoom("x", 0, nil); room.HeldMiB != 500 || len(room.Conservative) != 0 {
		t.Fatalf("room after RssAnon %+v", room)
	}
	h.release(g1)
	h.release(g2)
	h.unloadNow("s1")
	h.noInst("s1")
	h.wantState("s2", "ready")
	if h.c.ns("a").holder != "" {
		t.Fatal("a is let go")
	}
}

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

func TestLocalRole_WaitsThenEvictsIdleOnes(t *testing.T) {
	h := localHarness(t, 9000) // budget 7,800
	h.scripted("s1", serverShaped("a", 5000))
	h.scripted("s2", serverShaped("d", 5000))
	g1 := h.localUp("s1", "a")
	// s1 is busy: s2 waits, and says why
	w := h.request("s2")
	if len(h.wlaunches) != 1 {
		t.Fatalf("s2 launched its worker while it cannot fit: %d", len(h.wlaunches))
	}
	r := h.scriptReport("s2")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "role host on the scheduler's own machine: host-1 has 7,800 MiB available") ||
		!strings.Contains(r.Reason, "this role needs 5,000 MiB (ram_mib)") || !strings.Contains(r.Reason, "it will NOT start until memory frees on host-1") {
		t.Fatalf("busy: %s %q", r.Action, r.Reason)
	}
	// idle: s1 is unloaded first, then s2 starts
	h.release(g1)
	h.advance(2 * time.Minute)
	h.memAvailable(9000)
	h.settleAll()
	h.noInst("s1")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.9:50101"})
	if g := h.lastGeneric(); !g.Local || g.Profile != "s2" {
		t.Fatalf("serving launch %+v", g)
	}
	h.healthy("s2")
	h.release(h.granted(w))
}

func TestLocalRole_Refusals(t *testing.T) {
	cases := map[string]struct {
		src, want string
		mod       func(*harness)
	}{
		"device memory": {src: strings.Replace(serverShaped("a", 1000), "mem(ram_mib = 1000)", "mem(device_mib = 1, ram_mib = 1000)", 1),
			want: "takes only roles without device memory"},
		"not serving": {src: `
def plan(req, fleet):
    e = engine("loc")
    w = role(fleet.local(), e, program = "server", name = "w1", needs = mem(ram_mib = 10))
    h = role("a", e, program = "rpc", name = "host", serves = True, needs = mem(device_mib = 10))
    return plan([w, h], api = "chat")
`, want: "only the serving role of a plan may run there"},
		// review 5-3: the local launcher feeds no log filter, so a plan that
		// learns from the serving role's log is refused, not left to learn
		// nothing and warn at every load
		"log_match": {src: strings.Replace(serverShaped("a", 1000), `api = "chat")`, `api = "chat", log_match = ["size = "])`, 1) + `
def on_ready(lines, need):
    return {}
`, want: "role host on the scheduler's own machine (host-1): learning from the log of a role on the scheduler's machine is not supported: its plan may not have log_match (nor on_end, which reads the same lines)"},
		"alone": {src: `
def plan(req, fleet):
    return plan([role(fleet.local(), engine("loc"), program = "server", serves = True, needs = mem(ram_mib = 10))], api = "chat")
`, want: "the plan needs a role on a node besides it"},
		"not allowed": {src: serverShaped("a", 1000), mod: func(h *harness) { h.c.local.Allowed = nil }, want: "local launches are off: no engine build is allowed on the scheduler's machine; see docs/script-profiles.md"},
		"no launcher": {src: serverShaped("a", 1000), mod: func(h *harness) { h.c.local = nil }, want: "node must be a node or a node name, got NoneType"},
		"other bytes": {src: serverShaped("a", 1000), mod: func(h *harness) {
			h.c.local.Allowed[locPkg.Ref] = "sha256:" + strings.Repeat("0", 64)
		}, want: "engine build loc/b1 in the store is not the one the allowlist (LLM_SCHEDULER_LOCAL_ENGINES) pins"},
		"switched off": {src: serverShaped("a", 1000), mod: func(h *harness) { h.cfg.ExcludeNodes = []string{"host-1"}; h.viewChanged() }, want: "node must be a node or a node name, got NoneType"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := localHarness(t, 20000)
			if tc.mod != nil {
				tc.mod(h)
			}
			h.scripted("s", tc.src)
			r := h.scriptReport("s")
			if r.Action != PlanReject || !strings.Contains(r.Reason, tc.want) {
				t.Fatalf("%s %q, want %q", r.Action, r.Reason, tc.want)
			}
		})
	}
}

// The local node in the fleet facts: never in fleet.nodes(), its own
// platform, the allowed builds of the store, the budget as free_ram_mib.
func TestLocalRole_NodeFacts(t *testing.T) {
	h := localHarness(t, 20000)
	var local *script.NodeFacts
	for _, f := range h.c.scriptNodes() {
		if f.Local {
			f := f
			local = &f
		}
	}
	if local == nil || local.ID != "host-1" || local.Platform != "scheduler-test" || local.FreeRAMMiB != 18800 || local.FreeDeviceMiB != 0 ||
		len(local.Capabilities) != 1 || local.Capabilities[0] != agentproto.CapGenericLaunch || local.LaunchesOff != "" ||
		len(local.EngineSets) != 1 || local.EngineSets[0] != (script.EngineRef{Engine: "loc", Build: "b1"}) {
		t.Fatalf("local facts %+v", local)
	}
	h2 := localHarness(t, 0)
	for _, f := range h2.c.scriptNodes() {
		if f.Local && f.FreeRAMMiB != -1 {
			t.Fatalf("unread memory: %+v", f)
		}
	}
	// launches off (the allowlist empty or unusable): still reported, saying so
	for name, off := range map[string]*LocalLaunch{"empty": {Platform: "scheduler-test", Engines: locStore{}},
		"off": {Platform: "scheduler-test", Engines: locStore{}, Allowed: locAllowed().Allowed, Off: "no key folder"}} {
		h2.c.local = off
		var got *script.NodeFacts
		for _, f := range h2.c.scriptNodes() {
			if f.Local {
				f := f
				got = &f
			}
		}
		if got == nil || !strings.HasPrefix(got.LaunchesOff, "local launches are off: ") ||
			len(got.EngineSets) != 0 || len(got.Capabilities) != 0 {
			t.Fatalf("%s: launches off facts %+v", name, got)
		}
	}
	h2.c.local = nil // no local launcher (no agents in cmd/llm-scheduler): no such node, as before R4
	for _, f := range h2.c.scriptNodes() {
		if f.Local {
			t.Fatal("no local launcher: the machine is no script node")
		}
	}
	// a script reads the fact and fails with its own words
	h3 := localHarness(t, 20000)
	h3.c.local.Allowed = nil
	h3.scripted("s", `
def plan(req, fleet):
    if fleet.local().launches_off:
        fail("this profile needs the scheduler's machine: " + fleet.local().launches_off)
`)
	if r := h3.scriptReport("s"); r.Action != PlanReject || !strings.Contains(r.Reason, "this profile needs the scheduler's machine: local launches are off") {
		t.Fatalf("report %+v", r)
	}
}

// Random loads, unloads, crashes and memory readings of host: server-shaped
// script profiles beside llama: the invariants hold after every step (the
// harness checks them each step), the scheduler's machine is never held.
func TestLocalRole_RandomStepsKeepTheInvariants(t *testing.T) {
	ready, together := 0, 0
	for seed := int64(1); seed <= 6; seed++ {
		rng := rand.New(rand.NewSource(seed))
		h := localHarness(t, 12000)
		h.autoExit = true
		h.scripted("s1", serverShaped("a", 4000))
		h.scripted("s2", serverShaped("d", 4000))
		h.scripted("s3", serverShaped("d", 3000))
		names := []string{"s1", "s2", "s3"}
		var leases []*grant
		for step := 0; step < 60; step++ {
			p := names[rng.Intn(len(names))]
			switch rng.Intn(6) {
			case 0, 1:
				if h.c.insts[p] == nil && h.c.entries[p] == nil {
					h.request(p)
				}
			case 2:
				if in := h.c.insts[p]; in != nil && in.state == stStarting && in.phase == phWorkers {
					for i := len(h.wlaunches) - 1; i >= 0; i-- {
						if l := h.wlaunches[i]; l.spec.IID == in.iid {
							w := l.spec.Workers[0]
							h.step(evWorkersLaunched{iid: in.iid, res: WorkerResult{LaunchIDs: map[core.NodeID]string{w.Node: "l-" + string(w.Node)},
								Addrs: map[core.NodeID]string{w.Node: "192.0.2.9:50101"}}})
							break
						}
					}
				} else if in != nil && in.state == stStarting && in.child != nil {
					h.healthy(p)
				}
			case 3:
				for len(leases) > 0 {
					h.release(leases[0])
					leases = leases[1:]
				}
				h.advance(time.Duration(rng.Intn(180)) * time.Second)
			case 4:
				if in := h.c.insts[p]; in != nil && in.child != nil && in.state == stReady {
					h.exit(p, 1)
				}
			case 5:
				h.memAvailable(6000 + rng.Intn(10000))
			}
			up := 0
			for _, in := range h.c.insts {
				if in.state == stReady && in.script != nil && in.script.local {
					up++
				}
			}
			ready += up
			together = max(together, up)
			if ns := h.c.ns("host-1"); ns.holder != "" || ns.claim != "" {
				t.Fatalf("seed %d step %d: the scheduler's machine is held %q / claimed %q", seed, step, ns.holder, ns.claim)
			}
			for _, in := range h.c.insts {
				for _, pn := range in.placement.Nodes {
					if pn.ID == "host-1" {
						t.Fatalf("seed %d step %d: %s placed on the scheduler's machine", seed, step, in.prof.Name)
					}
				}
			}
		}
	}
	if ready < 50 || together < 2 {
		t.Fatalf("the steps barely ran roles there: %d ready instance-steps, at most %d at once", ready, together)
	}
	t.Logf("%d ready instance-steps, at most %d at once on the scheduler's machine", ready, together)
}

// Without a local node in the view (no local probe), the scheduler's
// machine is still a script node under its own name, and a role there
// runs: a role without device memory needs no probe.
func TestLocalRole_WithoutALocalProbeNode(t *testing.T) {
	h, _ := scriptHarness(t)
	h.cfg.Defaults.WatchdogFloorMiB = 1000
	h.c.local = locAllowed()
	h.viewChanged()
	h.memAvailable(20000)
	id, _ := h.c.serverMachine()
	var local *script.NodeFacts
	for _, f := range h.c.scriptNodes() {
		if f.Local {
			f := f
			local = &f
		}
	}
	if local == nil || local.ID != id || local.FreeRAMMiB != 19000 {
		t.Fatalf("local facts %+v (want id %s)", local, id)
	}
	h.scripted("s", serverShaped("a", 1000))
	w := h.request("s")
	h.rolesUp(map[core.NodeID]string{"a": "192.0.2.9:50101"})
	if g := h.lastGeneric(); !g.Local || string(g.Node) != id {
		t.Fatalf("serving launch %+v", g)
	}
	h.healthy("s")
	h.release(h.granted(w))
}
