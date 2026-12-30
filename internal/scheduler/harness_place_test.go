package scheduler

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The harness of tests about the scheduler's own rules (queue, eviction,
// recovery, lifecycle, placement): agents membership, every remote node with
// an agent that takes generic launches, and profiles that are scripts asking
// fleet.place for their nodes. A test says a need (and, when it matters, the
// nodes, tiers or node count); which engine would run is no part of it.

// fleetView gives every remote node of the harness's view an agent.
type fleetView struct{ *fakeView }

func (v fleetView) EngineFacts(id core.NodeID) (EngineNodeFacts, bool) {
	n, ok := v.get(id)
	if !ok || n.Local {
		return EngineNodeFacts{}, false
	}
	return EngineNodeFacts{Name: n.Hostname, Platform: "linux-x86_64", Capabilities: []string{agentproto.CapGenericLaunch}}, true
}

func fleetHarness(t fatalT) *harness {
	h := newHarness(t)
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.c.agents = true
	h.c.view = fleetView{h.view}
	h.autoRoles = true
	return h
}

// Placement options of a placed profile (what its script reads).
const (
	optNeed     = "need_mib"
	optNodes    = "nodes"
	optTiers    = "tiers"
	optMaxNodes = "max_nodes"
	optSplit    = "split"
	optReady    = "ready_timeout_s"
)

// fleetPlaceScript runs one role on every node it uses, each with its share;
// the first one serves. With nodes given it names them, as a pinned profile
// does; otherwise it asks fleet.place for need_mib. No room now: the request
// waits; a need no set of nodes can hold: refused.
const fleetPlaceScript = `
def ints(s):
    return [int(x) for x in s.split(",")] if s else []

def plan(req, fleet):
    o = req.options
    need = int(o["need_mib"])
    if "nodes" in o:
        nodes = [fleet.node(n) for n in o["nodes"].split(",")]
        shares = [n.free_device_mib_if_evicted for n in nodes]
    else:
        pl = fleet.place(need_mib = need, max_nodes = int(o["max_nodes"]), prefer_last_loaded = "script profile " + req.profile,
                         tiers = o["tiers"].split(",") if "tiers" in o else None)
        if pl.reason == "no_fit":
            fleet.wait(pl.message)
        if not pl.ok:
            fail(pl.message)
        nodes = [n.node for n in pl.nodes]
        shares = [n.split_mib or n.budget_mib for n in pl.nodes]
    shares = ints(o.get("split", "")) or shares
    total = 0
    for x in shares:
        total += x
    e = engine("fake")
    roles = [role(n, e, program = "serve", args = ["--port", PORT], name = "serve" if i == 0 else "part-%d" % i, serves = i == 0,
                  needs = mem(device_mib = need * shares[i] // max(total, 1))) for i, n in enumerate(nodes)]
    return plan(roles, api = "chat", health = "/health", ready_timeout_s = int(o["ready_timeout_s"]))
`

// placed is a script profile that needs that many MiB; the mods change its
// options or the profile itself.
func (h *harness) placed(name string, needs int, mod ...func(*core.Profile)) *core.Profile {
	p := placedP(name, needs, mod...)
	h.cfg.Profiles[name] = p
	return p
}

func placedP(name string, needs int, mod ...func(*core.Profile)) *core.Profile {
	p := &core.Profile{Name: name, Kind: core.KindScript, Script: fleetPlaceScript, Options: map[string]string{
		optNeed: strconv.Itoa(needs), optMaxNodes: "4", optReady: "600"}}
	for _, m := range mod {
		m(p)
	}
	return p
}

// onNodes names the profile's nodes, in order.
func onNodes(ids ...string) func(*core.Profile) {
	return func(p *core.Profile) { p.Options[optNodes] = strings.Join(ids, ",") }
}

// splitAs shares the need over the nodes in these proportions.
func splitAs(parts ...int) func(*core.Profile) { return optInts(optSplit, parts) }

// inTiers allows only nodes of these tiers (by priority).
func inTiers(tiers ...int) func(*core.Profile) { return optInts(optTiers, tiers) }

func optInts(key string, vs []int) func(*core.Profile) {
	return func(p *core.Profile) {
		var s []string
		for _, v := range vs {
			s = append(s, strconv.Itoa(v))
		}
		p.Options[key] = strings.Join(s, ",")
	}
}

// atMost bounds the number of nodes.
func atMost(n int) func(*core.Profile) {
	return func(p *core.Profile) { p.Options[optMaxNodes] = strconv.Itoa(n) }
}

// readyIn is how long the load may take.
func readyIn(d time.Duration) func(*core.Profile) {
	return func(p *core.Profile) { p.Options[optReady] = strconv.Itoa(int(d / time.Second)) }
}

// gpuNode is the fleet's third kind of node: a small discrete GPU of the
// last tier.
func gpuNode(free int) core.Node {
	return core.Node{ID: "node-g", Hostname: "node-g", Online: true, Addr: "192.0.2.1:50052",
		TotalMiB: 8000, FreeMiB: free, Priority: 3, HeadroomMiB: 200, LinkMBs: 11, Settle: 2 * time.Second}
}

// rolesReady answers the launches of a load's roles that do not serve.
func rolesReady(spec WorkerLaunchSpec) event {
	res := WorkerResult{LaunchIDs: map[core.NodeID]string{}, Addrs: map[core.NodeID]string{}}
	for _, w := range spec.Workers {
		res.LaunchIDs[w.Node] = "l-" + string(w.Node)
		res.Addrs[w.Node] = "192.0.2.99:50101"
	}
	return evWorkersLaunched{iid: spec.IID, res: res}
}

// completeRoles answers the held launches of roles that do not serve
// (autoRoles off).
func (h *harness) completeRoles() {
	h.t.Helper()
	ls := h.wlaunches
	h.wlaunches = nil
	for _, l := range ls {
		h.step(rolesReady(l.spec))
	}
}

// launchesEnded: every node's agent has seen its launch end and reported
// twice since.
func (h *harness) launchesEnded() {
	for _, n := range h.view.Nodes() {
		h.view.modify(n.ID, func(n *core.Node) { n.StopSeenAt, n.FiguresSinceStop = h.clk.Now(), 2 })
	}
}

// plan is the plan report of profile name, as Scheduler.Plan makes it: a
// script profile's script runs on the facts of now.
func (h *harness) plan(name string) PlanReport {
	h.t.Helper()
	p := h.c.cfg.Profiles[name]
	if !isScript(p) {
		return h.c.dryPlan(name)
	}
	return h.planOf(p)
}

// planOf is the plan report of script profile p, which need not be one of
// the configuration (a copy with other options, say).
func (h *harness) planOf(p *core.Profile) PlanReport {
	h.t.Helper()
	if h.c.insts[p.Name] != nil {
		return h.c.scriptDryPlan(p, nil, nil, 0)
	}
	plan, err := script.Run(context.Background(), p.Script, scriptRequestOf(p, h.c.cfg),
		runHost{nodes: h.c.scriptHostNodes(), shared: testScriptHost, measures: h.c.measureSnapshot(), reads: &readLog{},
			place: h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())}, script.Limits{})
	if err != nil {
		return h.c.scriptDryPlan(p, nil, err, 0)
	}
	return h.c.scriptDryPlan(p, &plan, nil, 0)
}

// placeNow is what fleet.place answers profile name's own request now.
func (h *harness) placeNow(name string) script.PlaceResult {
	h.t.Helper()
	p := h.cfg.Profiles[name]
	need, _ := strconv.ParseInt(p.Options[optNeed], 10, 64)
	most, _ := strconv.Atoi(p.Options[optMaxNodes])
	req := script.PlaceRequest{NeedMiB: need, MaxNodes: most, Evict: true, PreferLastLoaded: lastFileOf(p)}
	if t := p.Options[optTiers]; t != "" {
		req.Tiers = strings.Split(t, ",")
	}
	res, err := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes()).place(req)
	if err != nil {
		h.t.Fatalf("fleet.place for %s: %v", name, err)
	}
	return res
}

// neverHeld: w was refused at once because no set of nodes can hold the
// profile's need, and fleet.place gave these figures for it.
func (h *harness) neverHeld(w *waiter, needMiB, capacityMiB int64) *Error {
	h.t.Helper()
	res := h.placeNow(w.profile)
	if res.OK || res.Reason != script.PlaceExceedsCapacity || res.NeedMiB != needMiB || res.CapacityMiB != capacityMiB {
		h.t.Fatalf("fleet.place for %s: %+v, want %s with need %d and capacity %d", w.profile, res, script.PlaceExceedsCapacity, needMiB, capacityMiB)
	}
	e := h.failed(w, http.StatusServiceUnavailable, ReasonScriptRefused)
	if !strings.Contains(e.Message, res.Message) {
		h.t.Fatalf("the refusal %q does not carry fleet.place's words %q", e.Message, res.Message)
	}
	return e
}

// awayView is a fleetView that also knows machines of the scheduler's
// previous run whose agents have not registered again.
type awayView struct {
	fleetView
	absent []KnownAbsentNode
}

func (v awayView) KnownAbsent() []KnownAbsentNode { return v.absent }

// knownAbsent sets those machines.
func (h *harness) knownAbsent(ns ...KnownAbsentNode) {
	h.c.view = awayView{fleetView: fleetView{h.view}, absent: ns}
}

// commandP is a command profile for the scheduler's own machine.
func commandP(name string, needs int) *core.Profile {
	return &core.Profile{Name: name, Kind: core.KindCommand, Cmd: "serve --port ${PORT}", CheckEndpoint: "/ready", NeedsMiB: needs}
}

// reserveOn makes the reservation gate decide, with these margins.
func reserveOn(c *config.Config, marginMiB int) {
	c.Defaults.PlacementUsesReserved, c.Defaults.MarginMeasuredMiB = true, marginMiB
}
