package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Profiles of kind script (engine-agnostic profiles). The scheduler knows no
// engine. When such a profile must load, its script runs off the event loop
// (effScriptRun) against a copy of the node facts the core holds now; its
// plan comes back as an event. The plan's serving role names one node and
// what it needs there; the core checks that against the node's free memory
// with the same figures and the same holder/claim/eviction bookkeeping as
// any load, and starts an instance whose child is a generic launch on that
// node's agent (GenericLauncher, the pool). From then on it is an instance
// like any other: the queue, eviction, ttl, drain, leases, failure backoff,
// node loss and force unload treat it alike.
//
// This release runs plans of one role. A plan with more roles is refused
// with "not supported yet": starting the helpers first and handing their
// addresses to the serving role needs launches the core tracks one by one,
// which is not built.
//
// State machine of a script load (entry -> instance):
//
//	entry, no plan     -> effScriptRun (one at a time per entry)
//	evScriptPlanned    -> error: every waiter refused (503 script refused), audit/history
//	plan               -> checks (one role, node usable, capability, never fits)
//	                   -> fits a free node now: startScript (instance starting, phLaunching)
//	                   -> held by an evictable instance: claim + evict, then start on the claim
//	                   -> otherwise wait (queue_timeout); the plan is run again after scriptReplan
//	startScript        -> effStart{generic}: the pool sends the generic launch
//	evChildStarted     -> phLoading, load deadline = ready_timeout_s
//	evHealthy          -> ready (agent ready + the scheduler's own GET of the plan's health path)
//	release / ttl / evict / unload / exit -> as any instance

// scriptReplan is how long a waiting script load keeps its plan before the
// script is run again (the facts it chose from may have changed).
const scriptReplan = 5 * time.Second

// Reasons of a refused script load.
const (
	// ReasonScriptRefused: the script failed (fail(), an error, a timeout,
	// an invalid plan) or its plan cannot be run by this release.
	ReasonScriptRefused Reason = "script refused"
	// ReasonNotCapable: the plan's node cannot take a generic launch of the
	// kind it needs (its agent does not advertise the capability).
	ReasonNotCapable Reason = "node not capable"
)

// API families of a script plan.
const (
	FamilyChat   = "chat"
	FamilyImages = "images"
	FamilyAudio  = "audio"
)

// isScript: p is a kind: script profile.
func isScript(p *core.Profile) bool { return p != nil && p.Kind == core.KindScript }

// EngineNodeFacts is what an agent view knows about a node beyond core.Node,
// for profile scripts and generic launches.
type EngineNodeFacts struct {
	Name         string
	Platform     string
	Capabilities []string
	EngineSets   []script.EngineRef
	// MemAvailableMiB is the machine's MemAvailable as last reported; 0 when
	// unknown.
	MemAvailableMiB int64
	Devices         []script.Device
}

// EngineFactsView is implemented by a node view that has agent facts (the
// pool). Without it no node can run a script's plan.
type EngineFactsView interface {
	EngineFacts(id core.NodeID) (EngineNodeFacts, bool)
}

// GenericLaunchSpec is the generic launch of a script instance's role.
type GenericLaunchSpec struct {
	IID         uint64
	Profile     string
	InstanceKey string
	Label       string
	Node        core.NodeID
	Role        string
	// Spec is sent as the launch's generic object; Spec.APIKey is the new
	// per-launch key the proxy then sends.
	Spec               agentproto.GenericSpec
	MinMemAvailableMiB int64
}

// GenericLauncher is implemented by a WorkerLauncher that can start a
// generic launch (the pool). StartGeneric returns once the agent accepted
// the launch; its child is ready when the agent reports ready and the
// scheduler's own GET of the health path answers.
type GenericLauncher interface {
	StartGeneric(ctx context.Context, spec GenericLaunchSpec) (instance.Child, error)
}

// scriptRun is the script run of a queue entry.
type scriptRun struct {
	gen     uint64
	running bool
	plan    *script.Plan
	err     error
	at      time.Time // when the result came
	took    time.Duration
}

// scriptInst is what a script instance runs.
type scriptInst struct {
	plan script.Plan
	role script.Role // the serving role
	// peak is the most the node gave up for the instance after ready (its
	// free figure at creation less its free figure), 0 until measured.
	peak int
}

type (
	effScriptRun struct {
		profile string
		gen     uint64
		src     string
		req     script.Request
		nodes   []script.NodeFacts
	}
	evScriptPlanned struct {
		profile string
		gen     uint64
		plan    script.Plan
		err     error
		took    time.Duration
	}
)

func (effScriptRun) isEffect()   {}
func (evScriptPlanned) isEvent() {}

// family is the API family of a script instance; "" for any other.
func (in *inst) family() string {
	if in == nil || in.script == nil {
		return ""
	}
	return in.script.plan.API
}

// oneJob: the instance takes one request at a time (images family); the
// others wait in the profile's queue entry.
func (in *inst) oneJob() bool { return in.family() == FamilyImages }

// scriptRequest is the req value of p's script.
func scriptRequest(p *core.Profile) script.Request {
	opts := map[string]string{}
	for k, v := range p.Options {
		opts[k] = v
	}
	return script.Request{Profile: p.Name, Model: p.Name, Options: opts}
}

// scriptNodes are the nodes a script may use, as the placer sees them: every
// agent node that is eligible and takes new load, in preference order (tier
// priority, then free memory, then id). A free node shows its live budget;
// a node something of ours holds or claims shows its plan budget (what it
// has with ours unloaded), since the load may evict for it.
func (c *schedCore) scriptNodes() []script.NodeFacts {
	ev, _ := c.view.(EngineFactsView)
	if ev == nil {
		return nil
	}
	type ranked struct {
		f    script.NodeFacts
		prio int
	}
	var out []ranked
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || n.Local || !c.eligible(id) || c.noNewLoad(id) {
			continue
		}
		facts, ok := ev.EngineFacts(id)
		if !ok {
			continue
		}
		dev, ram := c.scriptRoom(id, n, facts, !c.isFree(id))
		name := facts.Name
		if name == "" {
			name = n.Hostname
		}
		f := script.NodeFacts{ID: string(id), Name: name, Platform: facts.Platform, Tier: strconv.Itoa(n.Priority),
			FreeDeviceMiB: max(dev, 0), FreeRAMMiB: max(ram, 0), TotalDeviceMiB: int64(n.TotalMiB), SharedMemory: n.SharedMemory,
			Devices: slices.Clone(facts.Devices), Capabilities: slices.Clone(facts.Capabilities), EngineSets: slices.Clone(facts.EngineSets)}
		out = append(out, ranked{f: f, prio: n.Priority})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].prio != out[j].prio {
			return out[i].prio < out[j].prio
		}
		if out[i].f.FreeDeviceMiB != out[j].f.FreeDeviceMiB {
			return out[i].f.FreeDeviceMiB > out[j].f.FreeDeviceMiB
		}
		return out[i].f.ID < out[j].f.ID
	})
	nodes := make([]script.NodeFacts, len(out))
	for i, r := range out {
		nodes[i] = r.f
	}
	return nodes
}

// floorOf is node n's watchdog floor: its agent's, else the setting.
func (c *schedCore) floorOf(n core.Node) int64 {
	if n.WatchdogFloorMiB > 0 {
		return int64(n.WatchdogFloorMiB)
	}
	return int64(c.cfg.Defaults.WatchdogFloorMiB)
}

// scriptRoom is what node id has for a script role: its device budget and
// its system memory. empty: with ours unloaded (the plan budget), else now
// (the live budget, the reservations of the reserve rule included). On a
// node whose device memory is its system memory both are the one pool; on a
// discrete GPU the system memory is MemAvailable less the watchdog floor
// (with ours unloaded: the machine's memory less the floor), -1 when not
// known.
func (c *schedCore) scriptRoom(id core.NodeID, n core.Node, facts EngineNodeFacts, empty bool) (dev, ram int64) {
	if empty {
		dev = int64(c.planBudget(id, n))
	} else {
		dev = int64(c.liveBudget(id, n))
	}
	if n.SharedMemory {
		return dev, dev
	}
	floor := c.floorOf(n)
	switch {
	case empty && n.SystemMiB > 0:
		return dev, int64(n.SystemMiB) - floor
	case !empty && facts.MemAvailableMiB > 0:
		return dev, facts.MemAvailableMiB - floor
	}
	return dev, -1
}

// scriptFits says whether need fits dev and ram (scriptRoom): on a shared
// memory node device and system memory are one pool and the sum must fit;
// on a discrete GPU each must fit its own (an unknown system figure is left
// to the agent's would_not_fit check). why says what is short.
func scriptFits(n core.Node, need script.Need, dev, ram int64) (bool, string) {
	if n.SharedMemory {
		if t := need.DeviceMiB + need.RAMMiB; t > dev {
			return false, fmt.Sprintf("needs %d MiB (device %d + system %d, one pool on a shared-memory node), %d MiB free", t, need.DeviceMiB, need.RAMMiB, dev)
		}
		return true, ""
	}
	if need.DeviceMiB > dev {
		return false, fmt.Sprintf("needs %d MiB of device memory, %d MiB free", need.DeviceMiB, dev)
	}
	if ram >= 0 && need.RAMMiB > ram {
		return false, fmt.Sprintf("needs %d MiB of system memory, %d MiB available above the watchdog floor", need.RAMMiB, ram)
	}
	return true, ""
}

// servingRole is the role of the plan that serves (the runtime makes sure
// there is exactly one).
func servingRole(p script.Plan) (script.Role, bool) {
	for _, r := range p.Roles {
		if r.Serves {
			return r, true
		}
	}
	return script.Role{}, false
}

// scriptErr is the refusal of a load whose script failed.
func scriptErr(p *core.Profile, err error) *Error {
	msg := err.Error()
	var se *script.Error
	if errors.As(err, &se) {
		msg = se.Error()
		if se.Kind == script.KindFail {
			msg = "the script refused the load: " + msg
		} else {
			msg = fmt.Sprintf("the script failed (%s): %s", se.Kind, msg)
		}
	}
	return err503(ReasonScriptRefused, fmt.Sprintf("profile %s: %s", p.Name, msg), queueRetryAfter)
}

// scriptCheck is what stops plan from running now: a refusal (refuse, the
// waiters are answered) or a reason to wait (wait), else the role's node
// and its figures.
type scriptCheck struct {
	refuse *Error
	wait   string
	role   script.Role
	id     core.NodeID
	node   core.Node
	facts  EngineNodeFacts
}

// checkPlan applies the rules that do not depend on room: one role, the
// node known and usable, the capability, never fits.
func (c *schedCore) checkPlan(p *core.Profile, plan script.Plan) scriptCheck {
	refuse := func(r Reason, format string, a ...any) scriptCheck {
		return scriptCheck{refuse: err503(r, fmt.Sprintf("profile %s: ", p.Name)+fmt.Sprintf(format, a...), queueRetryAfter)}
	}
	if len(plan.Roles) != 1 {
		return refuse(ReasonScriptRefused, "the plan has %d roles; plans with more than one role (helpers whose address the serving role gets through addr()) are not supported yet", len(plan.Roles))
	}
	role, ok := servingRole(plan)
	if !ok {
		return refuse(ReasonScriptRefused, "the plan has no serving role")
	}
	if addrRef.MatchString(strings.Join(role.Args, " ")) || anyEnvAddr(role.Env) {
		return refuse(ReasonScriptRefused, "role %s uses addr(); plans with more than one role are not supported yet", role.Name)
	}
	id := core.NodeID(role.Node)
	n, ok := c.node(id)
	if !ok {
		return scriptCheck{wait: fmt.Sprintf("node %s of the plan is not in the view", role.Node)}
	}
	if n.Local {
		return refuse(ReasonNotCapable, "node %s is the scheduler's own machine, which takes no generic launch", role.Node)
	}
	ev, _ := c.view.(EngineFactsView)
	if ev == nil {
		return refuse(ReasonNotCapable, "no agent view: generic launches need membership agents")
	}
	facts, ok := ev.EngineFacts(id)
	if !ok {
		return scriptCheck{wait: fmt.Sprintf("node %s has no active agent", c.nodeName(id))}
	}
	if !slices.Contains(facts.Capabilities, agentproto.CapGenericLaunch) {
		return refuse(ReasonNotCapable, "the agent of node %s does not advertise %s, so it cannot run engine %s", c.nodeName(id), agentproto.CapGenericLaunch, role.Engine)
	}
	if role.Runtime == agentproto.RuntimeContainer && !slices.Contains(facts.Capabilities, agentproto.CapContainerLaunch) {
		return refuse(ReasonNotCapable, "the agent of node %s does not advertise %s, so it cannot run the container of engine %s", c.nodeName(id), agentproto.CapContainerLaunch, role.Engine)
	}
	dev, ram := c.scriptRoom(id, n, facts, true)
	if ok, why := scriptFits(n, role.Needs, dev, ram); !ok {
		e := err503(ReasonDoesNotFit, fmt.Sprintf("profile %s: role %s can never fit node %s, even with nothing of ours on it: %s", p.Name, role.Name, c.nodeName(id), why), 0)
		e.RetryAfter = 0 // permanent, as any does-not-fit
		e.NeedMiB, e.CapacityMiB = int(role.Needs.DeviceMiB+role.Needs.RAMMiB), int(dev)
		return scriptCheck{refuse: e}
	}
	return scriptCheck{role: role, id: id, node: n, facts: facts}
}

var addrRef = regexp.MustCompile(`\{addr:[^{}]*\}`)

func anyEnvAddr(env map[string]string) bool {
	for _, v := range env {
		if addrRef.MatchString(v) {
			return true
		}
	}
	return false
}

// scriptPlan returns e's plan. A waiting entry's plan older than
// scriptReplan is run again (the facts it chose from may have changed); the
// old plan is used until the new one comes. It reports false while there is
// no plan yet (the first run is under way).
func (c *schedCore) scriptPlan(e *entry) (*scriptRun, bool) {
	r := e.script
	have := r != nil && (r.plan != nil || r.err != nil)
	if r != nil && (r.running || have && c.now.Sub(r.at) < scriptReplan) {
		return r, have
	}
	if r == nil {
		r = &scriptRun{}
		e.script = r
	}
	r.gen, r.running = c.next(), true
	c.effects = append(c.effects, effScriptRun{profile: e.prof.Name, gen: r.gen, src: e.prof.Script, req: scriptRequest(e.prof), nodes: c.scriptNodes()})
	c.changed = true
	return r, have
}

// scriptPlanned takes a script run's result.
func (c *schedCore) scriptPlanned(ev evScriptPlanned) {
	e := c.entries[ev.profile]
	if e == nil || e.script == nil || e.script.gen != ev.gen {
		return // the entry went (answered, cancelled) or ran again meanwhile
	}
	r := e.script
	r.running, r.at, r.took = false, c.now, ev.took
	if ev.err != nil {
		r.plan, r.err = nil, ev.err
	} else {
		pl := ev.plan
		r.plan, r.err = &pl, nil
	}
	c.changed = true
}

// evalScriptEntry is the queue pass of a script profile's entry (evalEntry
// hands it over after the shutdown and backoff rules).
func (c *schedCore) evalScriptEntry(e *entry) {
	p := e.prof
	if in := c.insts[p.Name]; in != nil {
		// ready and able to take one more (an images instance between jobs),
		// or the old instance must go first (draining, stopping)
		if in.state == stReady && !(in.oneJob() && in.inFlight > 0) && len(e.waiters) > 0 && !e.claimed() {
			c.admitEntry(in)
			return
		}
		if !e.claimed() && len(e.waiters) == 0 {
			c.deleteEntry(e)
			return
		}
		c.scriptTimeout(e, fmt.Sprintf("waiting for the %s instance (%s)", p.Name, in.state))
		return
	}
	if e.claimed() {
		switch {
		case c.claimBroken(e):
			c.dropClaim(e)
			if len(e.waiters) == 0 {
				c.deleteEntry(e)
				return
			}
		case len(e.waiters) == 0 && !e.stoppedAny:
			c.dropClaim(e)
			c.deleteEntry(e)
			return
		case c.claimSettled(e):
			if c.scriptStartOnClaim(e) {
				return
			}
			if len(e.waiters) == 0 {
				c.deleteEntry(e)
				return
			}
		default:
			return // victims stopping, nodes settling
		}
	}
	if len(e.waiters) == 0 {
		c.deleteEntry(e)
		return
	}
	r, ok := c.scriptPlan(e)
	if !ok {
		c.scriptTimeout(e, "the profile script is running")
		return
	}
	if r.err != nil {
		c.refuseScript(e, scriptErr(p, r.err), r)
		return
	}
	chk := c.checkPlan(p, *r.plan)
	if chk.refuse != nil {
		c.refuseScript(e, chk.refuse, r)
		return
	}
	if chk.wait != "" {
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+chk.wait)
		c.scriptTimeout(e, chk.wait)
		return
	}
	id := chk.id
	if c.isFree(id) {
		dev, ram := c.scriptRoom(id, chk.node, chk.facts, false)
		if ok, why := scriptFits(chk.node, chk.role.Needs, dev, ram); ok {
			c.deleteEntry(e)
			c.startScript(e, *r.plan, chk.role)
			return
		} else {
			c.noteHeld(e, heldNoPlan, nil, heldPrefix+fmt.Sprintf("node %s: %s", c.nodeName(id), why))
			c.scriptTimeout(e, fmt.Sprintf("node %s: %s", c.nodeName(id), why))
			return
		}
	}
	ns := c.ns(id)
	if ns.holder != "" && ns.claim == "" && ns.settle == setNone {
		if v := c.insts[ns.holder]; v != nil && v.victimOf == "" && c.evictable(v, e.clock) {
			c.claimFor(e, []core.PlacedNode{{ID: id}}, []string{v.prof.Name}, "")
			return
		}
		why := fmt.Sprintf("node %s is held by %s, which cannot be evicted yet", c.nodeName(id), ns.holder)
		c.noteHeld(e, heldNoEvictable, []string{ns.holder}, heldPrefix+why)
		c.scriptTimeout(e, why)
		return
	}
	why := fmt.Sprintf("node %s is not free (%s)", c.nodeName(id), c.notFreeWhy(id))
	c.noteHeld(e, heldNoPlan, nil, heldPrefix+why)
	c.scriptTimeout(e, why)
}

// notFreeWhy says why node id is not free, in a few words.
func (c *schedCore) notFreeWhy(id core.NodeID) string {
	ns := c.ns(id)
	switch {
	case ns.holder != "":
		return "held by " + ns.holder
	case ns.claim != "":
		return "claimed by " + ns.claim
	case ns.settle != setNone:
		return ns.settle.String()
	case ns.projecting != 0:
		return "a projection pass runs there"
	}
	return "it takes no new load now"
}

// scriptStartOnClaim starts a script load on its claimed node once the
// victims are gone; false when it does not fit there (the claim is dropped).
func (c *schedCore) scriptStartOnClaim(e *entry) bool {
	r := e.script
	if r == nil || r.plan == nil {
		c.dropClaim(e)
		return false
	}
	chk := c.checkPlan(e.prof, *r.plan)
	if chk.refuse != nil || chk.wait != "" || len(e.claim) != 1 || e.claim[0] != chk.id {
		c.dropClaim(e)
		return false
	}
	if c.anyJustReleased(core.Placement{Nodes: claimNodes(e.claim)}) {
		dev, ram := c.scriptRoom(chk.id, chk.node, chk.facts, false)
		if ok, _ := scriptFits(chk.node, chk.role.Needs, dev, ram); !ok {
			return true // the release may not show yet: decide on the next figures
		}
	}
	dev, ram := c.scriptRoom(chk.id, chk.node, chk.facts, false)
	if ok, why := scriptFits(chk.node, chk.role.Needs, dev, ram); !ok {
		ns := c.ns(chk.id)
		ns.emptyClaim, ns.hasClaim = c.freeMiB(chk.id, chk.node), true
		c.log.Info("claimed node no longer fits the script plan; claim dropped", "profile", e.prof.Name, "node", chk.id, "why", why)
		c.dropClaim(e)
		return false
	}
	c.dropClaim(e)
	c.deleteEntry(e)
	c.startScript(e, *r.plan, chk.role)
	return true
}

// scriptTimeout answers an entry whose clock passed queue_timeout.
func (c *schedCore) scriptTimeout(e *entry, why string) {
	if e.claimed() || e.clock < c.cfg.Defaults.QueueTimeout {
		return
	}
	c.log.Warn("queue timeout", "profile", e.prof.Name, "waited", e.clock, "reason", string(ReasonClusterBusy), "detail", why, "waiters", len(e.waiters))
	c.answerEntry(e, err503(ReasonClusterBusy, fmt.Sprintf("no room for %s within queue_timeout: %s", e.prof.Name, why), queueRetryAfter))
}

// refuseScript answers every waiter of e with err and records the refusal
// with the script's plan or error.
func (c *schedCore) refuseScript(e *entry, err *Error, r *scriptRun) {
	data := map[string]any{"reason": string(err.Reason), "message": err.Message}
	var se *script.Error
	if r != nil && errors.As(r.err, &se) {
		data["script_error"] = map[string]any{"kind": string(se.Kind), "message": se.Msg, "pos": se.Pos}
	}
	if r != nil && r.plan != nil {
		data["plan"] = planData(*r.plan)
	}
	c.log.Warn("script load refused", "profile", e.prof.Name, "reason", string(err.Reason), "message", err.Message, "detail", data)
	c.answerEntry(e, err) // the refusal is recorded (history requestRefused) with the script's message and position
}

// planData is a plan as history and the API keep it (no key: the plan has
// none; the key is made at launch).
func planData(p script.Plan) map[string]any {
	roles := make([]map[string]any, 0, len(p.Roles))
	for _, r := range p.Roles {
		roles = append(roles, map[string]any{"name": r.Name, "node": r.Node, "engine": r.Engine, "build": r.Build, "runtime": r.Runtime,
			"program": r.Program, "image": r.Image, "needs": map[string]any{"device_mib": r.Needs.DeviceMiB, "ram_mib": r.Needs.RAMMiB}, "serves": r.Serves})
	}
	return map[string]any{"api": p.API, "keep": p.Keep, "health": p.Health, "ready_timeout_s": p.ReadyTimeoutS, "roles": roles, "files": p.Files}
}

// startScript holds the role's node and creates the instance, then sends the
// generic launch (effStart). e is the entry it was started for (deleted).
func (c *schedCore) startScript(e *entry, plan script.Plan, role script.Role) {
	p := e.prof
	if c.insts[p.Name] != nil {
		panic(fmt.Sprintf("scheduler: second instance for %s", p.Name))
	}
	id := core.NodeID(role.Node)
	n, _ := c.node(id)
	budget := c.liveBudget(id, n)
	pl := core.Placement{Nodes: []core.PlacedNode{{ID: id, BudgetMiB: budget}}, Host: id}
	in := &inst{iid: c.next(), prof: p, state: stStarting, phase: phLaunching, placement: pl,
		created: c.now, waiters: e.waiters, entryCreated: e.created, entrySeq: e.seq, entryClock: e.clock,
		gone: make(chan struct{}), cutBy: new(atomic.Pointer[Error]), script: &scriptInst{plan: plan, role: role}}
	in.key = instanceKey(c.now, in.iid)
	for _, w := range e.waiters {
		if w.benchRun != "" {
			in.benchRun = w.benchRun
			break
		}
	}
	ns := c.ns(id)
	switch {
	case ns.holder != "":
		panic(fmt.Sprintf("scheduler: node %s placed for %s but held by %s", id, p.Name, ns.holder))
	case ns.claim != "" && ns.claim != p.Name:
		panic(fmt.Sprintf("scheduler: node %s placed for %s but claimed by %s", id, p.Name, ns.claim))
	}
	ns.holder, ns.claim, ns.heldChanged = p.Name, "", c.now
	c.insts[p.Name] = in
	in.baseFree = map[core.NodeID]int{}
	if raw, ok := c.raw[id]; ok && !raw.FreeUnknown {
		in.baseFree[id] = raw.FreeMiB // trackPeaks measures what the node gives up for it
	}
	c.changed = true
	c.emitState(in, RunningStarting)
	need := int(role.Needs.DeviceMiB + role.Needs.RAMMiB)
	c.log.Info("placement chosen", "profile", p.Name, "nodes", []string{string(id)}, "budgets", []int{budget}, "need_mib", need,
		"engine", role.Engine, "build", role.Build, "runtime", role.Runtime, "device_mib", role.Needs.DeviceMiB, "ram_mib", role.Needs.RAMMiB,
		"api", plan.API, "waiters", len(in.waiters))
	c.historyPlacement(in, []int{budget}, need, false) // trace.go: with the plan

	floor := c.floorOf(n)
	minAvail := floor + role.Needs.RAMMiB
	if n.SharedMemory {
		minAvail += role.Needs.DeviceMiB
	}
	files := slices.Clone(plan.Files)
	if files == nil {
		files = []string{}
	}
	spec := GenericLaunchSpec{IID: in.iid, Profile: p.Name, InstanceKey: in.key, Label: p.Name + " (" + role.Engine + "/" + role.Build + ")",
		Node: id, Role: role.Name, MinMemAvailableMiB: minAvail,
		Spec: agentproto.GenericSpec{Engine: role.Engine, Build: role.Build, Runtime: role.Runtime, Program: role.Program, Image: role.Image,
			Args: slices.Clone(role.Args), Env: cloneEnv(role.Env), HealthPath: plan.Health,
			ExpectMiB: role.Needs.DeviceMiB, ExpectRAMMiB: role.Needs.RAMMiB, ShmMiB: role.ShmMiB, APIKey: newAPIKey(), Files: files}}
	in.loadTimeout = time.Duration(max(plan.ReadyTimeoutS, 1)) * time.Second
	c.log.Info("starting generic launch", "profile", p.Name, "node", id, "engine", role.Engine, "build", role.Build, "runtime", role.Runtime)
	c.effects = append(c.effects, effStart{iid: in.iid, generic: &spec})
}

func cloneEnv(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// scriptTTL is the idle unload time of a script instance: keep "always"
// never unloads by ttl (as a profile ttl of 0 does), on_demand the
// profile's ttl as for any profile. Eviction and a manual unload still
// apply.
func (c *schedCore) ttlOf(in *inst) time.Duration {
	if in.script != nil && in.script.plan.Keep == "always" {
		return 0
	}
	return c.cfg.EffectiveTTL(in.prof)
}

// scriptNeedInfo is a script profile's need as the generic parts of the
// core see it (status lines, logs): its instance's serving role, else the
// queued plan's, else 0. Fit decisions on script loads never use it
// (scriptFits does).
func (c *schedCore) scriptNeedInfo(p *core.Profile) NeedInfo {
	var need script.Need
	if in := c.insts[p.Name]; in != nil && in.script != nil {
		need = in.script.role.Needs
	} else if e := c.entries[p.Name]; e != nil && e.script != nil && e.script.plan != nil {
		if r, ok := servingRole(*e.script.plan); ok {
			need = r.Needs
		}
	}
	info := NeedInfo{Source: NeedScript, BaseMiB: int(need.DeviceMiB + need.RAMMiB)}
	info.Need.MiB, info.Need.Measured = info.BaseMiB, true
	return info
}

// NeedScript is where a script profile's need comes from.
const NeedScript NeedSource = "the script's plan"

// noteScriptPeak keeps the most the node gave up for a ready script
// instance (in.cyclePeak, trackPeaks) as its measured peak.
func (c *schedCore) noteScriptPeaks() {
	for _, in := range c.insts {
		if in.script == nil {
			continue
		}
		for _, p := range in.cyclePeak {
			in.script.peak = max(in.script.peak, p)
		}
		if in.script.peak > 0 {
			k := scriptPeakKey(in.prof.Name, c.kinds[in.placement.Host], in.script.role.Build)
			c.scriptPeaks[k] = max(c.scriptPeaks[k], in.script.peak)
		}
	}
}

// scriptPeakKey keys a measured peak: profile, node kind, build.
func scriptPeakKey(profile, kind, build string) string { return profile + "|" + kind + "|" + build }

// ---- views ----

// ScriptRoleView is one role of a script plan as the plan and the status
// show it.
type ScriptRoleView struct {
	Name     string
	Node     string
	NodeName string
	Engine   string
	Build    string
	Runtime  string
	Program  string `view:"omitempty"`
	Image    string `view:"omitempty"`
	Args     []string
	Env      map[string]string `view:"omitempty"`
	// DeviceMiB and RAMMiB are what the role says it needs.
	DeviceMiB int64
	RAMMiB    int64
	// ShmMiB is a container role's /dev/shm size (0: the runtime's default).
	ShmMiB int64 `view:"omitempty"`
	Serves bool
	// FreeDeviceMiB and FreeRAMMiB are what its node has for it now (plan),
	// FreeRAMMiB -1 when not known; Fits and Why the fit check.
	FreeDeviceMiB int64  `view:"omitempty"`
	FreeRAMMiB    int64  `view:"omitempty"`
	Fits          bool   `view:"omitempty"`
	Why           string `view:"omitempty"`
}

// ScriptError is a script's own error, with its position.
type ScriptError struct {
	Kind    string
	Message string
	Pos     string
}

// ScriptView is the script part of a plan or of an instance's status.
type ScriptView struct {
	API           string
	Keep          string
	Health        string
	ReadyTimeoutS int
	Files         []string
	Roles         []ScriptRoleView
	// Error is set when the script failed; the plan is then empty.
	Error *ScriptError `view:"omitempty"`
	// RunMS is how long the run took (plan).
	RunMS int64 `view:"omitempty"`
	// MeasuredPeakMiB is the most the node gave up for the instance after it
	// was ready (status), and KnownPeakMiB the most measured for the same
	// profile, node kind and build in this run (plan and status). Shown
	// only; the role's stated need is what fit decisions use.
	MeasuredPeakMiB int `view:"omitempty"`
	KnownPeakMiB    int `view:"omitempty"`
}

func roleView(c *schedCore, r script.Role) ScriptRoleView {
	return ScriptRoleView{Name: r.Name, Node: r.Node, NodeName: c.nodeName(core.NodeID(r.Node)), Engine: r.Engine, Build: r.Build, Runtime: r.Runtime,
		Program: r.Program, Image: r.Image, Args: slices.Clone(r.Args), Env: cloneEnv(r.Env), DeviceMiB: r.Needs.DeviceMiB, RAMMiB: r.Needs.RAMMiB, ShmMiB: r.ShmMiB, Serves: r.Serves}
}

func planView(c *schedCore, p script.Plan) *ScriptView {
	v := &ScriptView{API: p.API, Keep: p.Keep, Health: p.Health, ReadyTimeoutS: p.ReadyTimeoutS, Files: slices.Clone(p.Files)}
	for _, r := range p.Roles {
		v.Roles = append(v.Roles, roleView(c, r))
	}
	return v
}

func scriptErrorView(err error) *ScriptError {
	var se *script.Error
	if errors.As(err, &se) {
		return &ScriptError{Kind: string(se.Kind), Message: se.Msg, Pos: se.Pos}
	}
	return &ScriptError{Kind: "internal", Message: err.Error()}
}

// instScriptView is the script part of in's status; nil for other kinds.
func (c *schedCore) instScriptView(in *inst) *ScriptView {
	if in.script == nil {
		return nil
	}
	v := planView(c, in.script.plan)
	v.MeasuredPeakMiB = in.script.peak
	v.KnownPeakMiB = c.scriptPeaks[scriptPeakKey(in.prof.Name, c.kinds[in.placement.Host], in.script.role.Build)]
	return v
}

// scriptDryPlan is the plan report of a script profile for a plan the
// caller ran (off the loop): what the queue would do with it now.
func (c *schedCore) scriptDryPlan(p *core.Profile, plan *script.Plan, runErr error, took time.Duration) PlanReport {
	r := PlanReport{Profile: p.Name, Host: core.HostNode}
	if in := c.insts[p.Name]; in != nil {
		r.Instance = in.state.String()
		switch in.state {
		case stReady:
			r.Action = PlanServe
			if in.oneJob() && in.inFlight > 0 {
				r.Action, r.Reason = PlanQueue, "the images instance runs one job at a time; the request would wait for the one in flight"
			}
		case stStarting:
			r.Action = PlanWait
		default:
			r.Action, r.Reason = PlanQueue, "the old instance is "+in.state.String()+"; the request would wait for it to go"
		}
		r.HostNode = in.placement.Host
		r.Script = c.instScriptView(in)
		return r
	}
	if c.shutdown {
		r.Action, r.Reason = PlanReject, "the scheduler is shutting down"
		return r
	}
	if b, on := c.backoffActive(p.Name); on {
		r.Action, r.Reason = PlanBackoff, fmt.Sprintf("profile %s is backed off after a failed load (until %s)", p.Name, b.until.Format(time.RFC3339))
		return r
	}
	if runErr != nil {
		r.Action, r.Reason = PlanReject, scriptErr(p, runErr).Message
		r.Script = &ScriptView{Error: scriptErrorView(runErr), RunMS: took.Milliseconds()}
		return r
	}
	r.Script = planView(c, *plan)
	r.Script.RunMS = took.Milliseconds()
	chk := c.checkPlan(p, *plan)
	switch {
	case chk.refuse != nil:
		r.Action, r.Reason = PlanReject, chk.refuse.Message
		return r
	case chk.wait != "":
		r.Action, r.Reason = PlanQueue, chk.wait
		return r
	}
	id := chk.id
	r.HostNode = id
	r.NeedMiB = int(chk.role.Needs.DeviceMiB + chk.role.Needs.RAMMiB)
	r.FitNeedMiB, r.NeedBasis, r.Measured = r.NeedMiB, string(NeedScript), true
	free := c.isFree(id)
	dev, ram := c.scriptRoom(id, chk.node, chk.facts, !free)
	ok, why := scriptFits(chk.node, chk.role.Needs, dev, ram)
	for i := range r.Script.Roles {
		if r.Script.Roles[i].Serves {
			r.Script.Roles[i].FreeDeviceMiB, r.Script.Roles[i].FreeRAMMiB, r.Script.Roles[i].Fits, r.Script.Roles[i].Why = dev, ram, ok, why
		}
	}
	r.Script.KnownPeakMiB = c.scriptPeaks[scriptPeakKey(p.Name, c.kinds[id], chk.role.Build)]
	r.Placement = []PlacedNodeStatus{{ID: id, BudgetMiB: int(dev), Role: RoleHost, Share: 1}}
	ns := c.ns(id)
	switch {
	case free && ok:
		r.Action = PlanStart
	case free:
		r.Action, r.Reason = PlanQueue, fmt.Sprintf("node %s: %s", c.nodeName(id), why)
	case ns.holder != "" && ns.claim == "" && ns.settle == setNone:
		v := c.insts[ns.holder]
		if v != nil && v.victimOf == "" && c.evictable(v, time.Hour) {
			r.Action = PlanEvict
			r.Victims = []PlanVictim{{Profile: v.prof.Name, Busy: v.inFlight > 0}}
		} else {
			r.Action, r.Reason = PlanQueue, fmt.Sprintf("node %s is held by %s, which cannot be evicted yet", c.nodeName(id), ns.holder)
		}
	default:
		r.Action, r.Reason = PlanQueue, fmt.Sprintf("node %s is not free (%s)", c.nodeName(id), c.notFreeWhy(id))
	}
	return r
}

// scriptPlanReport is Plan for a script profile: the facts are read on the
// loop, the script runs here (off the loop, bounded by its limits), and the
// plan is judged on the loop again.
func (s *Scheduler) scriptPlanReport(ctx context.Context, p *core.Profile) (PlanReport, error) {
	type facts struct {
		nodes []script.NodeFacts
		inst  bool
	}
	f, err := askRead(s, ctx, "script facts of "+p.Name, func(c *schedCore) facts {
		return facts{nodes: c.scriptNodes(), inst: c.insts[p.Name] != nil}
	})
	if err != nil {
		return PlanReport{}, err
	}
	var plan *script.Plan
	var runErr error
	var took time.Duration
	if !f.inst {
		t0 := time.Now()
		pl, err := s.runScript(ctx, p.Script, scriptRequest(p), f.nodes)
		took = time.Since(t0)
		if err != nil {
			runErr = err
		} else {
			plan = &pl
		}
		if plan != nil {
			s.noteFamily(p.Name, plan.API)
		}
	}
	return askRead(s, ctx, "script plan of "+p.Name, func(c *schedCore) PlanReport { return c.scriptDryPlan(p, plan, runErr, took) })
}

// runScript runs a profile script against nodes (off the loop).
func (s *Scheduler) runScript(ctx context.Context, src string, req script.Request, nodes []script.NodeFacts) (script.Plan, error) {
	return script.Run(ctx, src, req, runHost{nodes: nodes, shared: s.scriptHost}, s.opts.Scripts.Limits)
}

// noteFamily remembers the API family a profile's script last planned
// (Family, for routes checked before a load).
func (s *Scheduler) noteFamily(profile, family string) {
	s.famMu.Lock()
	defer supervise.Unlocked("scheduler", s.famMu.Unlock)
	s.families[profile] = family
}

// Family is the API family of profile model's script: the one its loaded
// instance serves, else the one its script last planned; "" when not known
// (never planned) or not a script profile.
func (s *Scheduler) Family(model string) string {
	p, _, ok := s.resolve(model)
	if !ok || !isScript(p) {
		return ""
	}
	if f := s.snap.Load().families[p.Name]; f != "" {
		return f
	}
	s.famMu.Lock()
	defer supervise.Unlocked("scheduler", s.famMu.Unlock)
	return s.families[p.Name]
}

// execScript runs a script for a queue entry off the loop.
func (s *Scheduler) execScript(ef effScriptRun) {
	s.goBg("scheduler.script", func(ctx context.Context) {
		t0 := time.Now()
		plan, err := s.runScript(ctx, ef.src, ef.req, ef.nodes)
		if err == nil {
			s.noteFamily(ef.profile, plan.API)
		}
		s.post(context.Background(), evScriptPlanned{profile: ef.profile, gen: ef.gen, plan: plan, err: err, took: time.Since(t0)})
	}, func(p any) {
		s.post(context.Background(), evScriptPlanned{profile: ef.profile, gen: ef.gen, err: internalErr(p)})
	})
}

// startGeneric starts a generic launch through the WorkerLauncher.
func (s *Scheduler) startGeneric(ctx context.Context, spec GenericLaunchSpec) (instance.Child, error) {
	g, ok := s.opts.Workers.(GenericLauncher)
	if !ok {
		return nil, fmt.Errorf("%s: this scheduler cannot start a generic launch (membership agents needed)", ReasonNotCapable)
	}
	return g.StartGeneric(ctx, spec)
}

// scriptProgram names what a role runs: its program, else its image.
func scriptProgram(r script.Role) string {
	if r.Program != "" {
		return r.Program
	}
	return r.Image
}

// scriptPinErr refuses a load of a script profile on chosen nodes: its
// script chooses them (it may read req.options for a node name).
func scriptPinErr(p *core.Profile) *Error {
	return &Error{Status: http.StatusBadRequest, Reason: ReasonScriptRefused,
		Message: fmt.Sprintf("profile %s is a script profile: its script chooses the nodes, so it cannot be loaded on chosen ones", p.Name)}
}
