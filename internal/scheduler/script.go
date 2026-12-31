package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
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
// A plan may have several roles, one per node (a model split over several
// machines: a host and its workers). Every role's node is part of the
// instance's placement and held by it, so the fit check, the claim, the
// eviction, leases, ttl, drain, node loss and force unload cover every role
// exactly as they cover the nodes of any multi-node load. The roles that do not
// serve are started first, together, as the load's worker launches
// (WorkerLauncher.Launch with WorkerTarget.Generic: the same lease renewals,
// state reads, exit reports and stop after the instance has gone); once
// each is ready, its reported host:port replaces {addr:<role>} in the
// serving role's args and env, and the serving role starts as the
// instance's child. A role that fails or exits ends the instance through the
// normal failure path; an unload stops the serving role first (the child),
// then the others (stopWorkers, after the child exited).
//
// State machine of a script load (entry -> instance):
//
//	entry, no plan     -> effScriptRun (one at a time per entry)
//	evScriptPlanned    -> error: every waiter refused (503 script refused), audit/history
//	plan               -> checks (one role per node, addr() only in the serving role,
//	                      every node usable, capability, never fits)
//	                   -> every role fits its free node now: startScript (all nodes held at once)
//	                   -> every node free and fitting or held by an evictable instance:
//	                      claim all nodes + evict, then start on the claim
//	                   -> otherwise wait (queue_timeout); nothing is held; the plan is run
//	                      again after scriptReplan
//	startScript        -> one role:  effStart{generic} (phLaunching)
//	                   -> more roles: effLaunchWorkers{generic targets} (phWorkers)
//	evWorkersLaunched  -> failed: failLoad (backoff); ready: {addr:} filled in, effStart{generic}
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
	// AwaitingFirstReport: the agent has registered and no heartbeat has
	// come since, so the node's figures are unknown, not short (see #86).
	AwaitingFirstReport bool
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
	// Local: the role runs on the scheduler's own machine (Options.Local,
	// locallaunch.go), not on an agent.
	Local bool
	// Spec is sent as the launch's generic object; Spec.APIKey is the new
	// per-launch key the proxy then sends.
	Spec               agentproto.GenericSpec
	MinMemAvailableMiB int64
	// MaskKeys are the instance's launch keys by role (the serving role's
	// env may hold other roles' keys, role_key): the launcher masks them
	// out of the launch's log before it keeps or writes it (MaskKeys).
	MaskKeys map[string]string
	// LogFilter, when the plan has log_match, is fed the launch's log
	// lines (measure.go); nil: none are kept.
	LogFilter *measure.Filter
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
	from    time.Time // when the last run began: the facts it saw
	took    time.Duration
	// place is the fleet.place facts and calls of the run that made plan
	// (scriptRefit); pending is the running one's, written off the loop
	// until its result comes.
	place, pending *placeInput
	reads          measureReads // the measurements the run read (measure.go)
	// stale: a measurement the plan read has changed since (measure.go
	// staleScriptPlan). A stale plan is never used: not to place, not to
	// start on a claim; the entry waits for the new run.
	stale bool
	// notNowWhy: err is a script.KindNotNow error and this was the named
	// node's state when the result came (scriptnotnow.go).
	notNowWhy  string
	notNowNode core.NodeID
	// leftNode: err is "no node" for a node that left the view while the
	// request could wait for it (scriptLeft); it waits as for an absent
	// forced node.
	leftNode core.NodeID
}

// scriptInst is what a script instance runs.
type scriptInst struct {
	// killed: a memory kill ended a role (measure.go
	// killClearsCyclePeaks): the cycle adds no cycle peak.
	killed bool
	plan   script.Plan
	role   script.Role // the serving role, as planned ({addr:} not filled in)
	need   int         // the plan's need when it started, counted as PlanReport.NeedMiB
	// addrs is the host:port each role that does not serve reported, by
	// role name, once they are ready (multi-role plans).
	addrs map[string]string
	// keys is the per-launch key of each role, by role name: the roles that
	// do not serve for {key:<role>} in the serving role's env (role_key),
	// and all of them to mask out of agent text (keymask.go). Kept in
	// memory only; never in a view, a log or the history.
	keys map[string]string
	// peak is the most the node gave up for the instance after ready (its
	// free figure at creation less its free figure), 0 until measured.
	peak int
	// filter keeps the serving role's log lines for on_ready (measure.go).
	filter *measure.Filter
	// serving: the periodic on_end while the instance serves
	// (scriptServingReduce): when it last started, the filter's Kept
	// then, and whether one is running.
	servingAt   time.Time
	servingKept uint64
	servingBusy bool
	// local: the serving role runs on the scheduler's own machine
	// (locallaunch.go). That node is not in the placement and its holder
	// slot is not taken; the machine's memory budget counts the role
	// (hostbudget.go localRoom).
	local bool
}

type (
	effScriptRun struct {
		profile string
		gen     uint64
		src     string
		req     script.Request
		nodes   []script.NodeFacts
		place   *placeInput // scriptplace.go
		// measures are the rows fleet.measured() reads (measure.go)
		measures measureSnap
	}
	evScriptPlanned struct {
		profile string
		gen     uint64
		plan    script.Plan
		err     error
		took    time.Duration
		reads   measureReads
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
	return script.Request{Profile: p.Name, Model: p.Name, Options: opts, Engines: maps.Clone(p.Engines)}
}

// scriptRequestOf is scriptRequest with the configuration's engine_settings
// (what engine_settings(name) returns), copied so a run never shares a map
// with a later snapshot.
func scriptRequestOf(p *core.Profile, cfg *config.Config) script.Request {
	req := scriptRequest(p)
	if cfg != nil && len(cfg.EngineSettings) > 0 {
		req.EngineSettings = make(map[string]map[string]any, len(cfg.EngineSettings))
		for e := range cfg.EngineSettings {
			req.EngineSettings[e] = cfg.EngineSettingsFor(e)
		}
	}
	return req
}

// scriptNodes are the nodes a script may use, as the placer sees them: every
// agent node that is eligible and takes new load, in preference order (tier
// priority, then memory with ours unloaded, then id). Each shows its live
// budget (free now, ours and reservations counted) and, when something of
// ours holds or claims it, its plan budget too (what it has with ours
// unloaded, the IfEvicted figures), since the load may evict for it.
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
		dev, ram := c.scriptRoom(id, n, facts, roomNow)
		edev, eram := dev, ram
		held := ""
		if !c.isFree(id) {
			edev, eram = c.scriptRoom(id, n, facts, roomIfEvicted)
			ns := c.ns(id)
			held = cmp.Or(ns.holder, ns.claim)
		}
		name := facts.Name
		if name == "" {
			name = n.Hostname
		}
		f := script.NodeFacts{ID: string(id), Name: name, Platform: facts.Platform, Tier: strconv.Itoa(n.Priority),
			FreeDeviceMiB: max(dev, 0), FreeRAMMiB: max(ram, -1), HeldBy: held, NoAuto: c.noAuto(n),
			FreeDeviceMiBIfEvicted: max(edev, 0), FreeRAMMiBIfEvicted: max(eram, -1),
			TotalDeviceMiB: int64(n.TotalMiB), SharedMemory: n.SharedMemory, LinkMBs: n.LinkMBs,
			Devices: slices.Clone(facts.Devices), Capabilities: slices.Clone(facts.Capabilities), EngineSets: slices.Clone(facts.EngineSets)}
		out = append(out, ranked{f: f, prio: n.Priority})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].prio != out[j].prio {
			return out[i].prio < out[j].prio
		}
		if out[i].f.FreeDeviceMiBIfEvicted != out[j].f.FreeDeviceMiBIfEvicted {
			return out[i].f.FreeDeviceMiBIfEvicted > out[j].f.FreeDeviceMiBIfEvicted
		}
		return out[i].f.ID < out[j].f.ID
	})
	nodes := make([]script.NodeFacts, len(out), len(out)+1)
	for i, r := range out {
		nodes[i] = r.f
	}
	if f, ok := c.localFacts(); ok {
		nodes = append(nodes, f) // fleet.nodes() never lists it (fleet.local())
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

// roomMode says which figures scriptRoom gives.
type roomMode int

const (
	// roomNow: the live budget and MemAvailable less the floor.
	roomNow roomMode = iota
	// roomIfEvicted: what eviction of our instance on the node would leave:
	// the plan budget, and MemAvailable less the floor plus the system
	// memory our holder there uses (ourRAMOn), at most the machine's memory
	// less the floor. Memory used by anything that is not ours stays used.
	roomIfEvicted
	// roomEmpty: the node with nothing at all on it (the plan budget, the
	// machine's memory less the floor): only for "can never fit".
	roomEmpty
)

// scriptRoom is what node id has for a script role: its device budget and
// its system memory, by mode. On a node whose device memory is its system
// memory both are the one pool; on a discrete GPU the system memory is -1
// when not known.
func (c *schedCore) scriptRoom(id core.NodeID, n core.Node, facts EngineNodeFacts, mode roomMode) (dev, ram int64) {
	if mode == roomNow {
		dev = int64(c.liveBudget(id, n))
	} else {
		dev = int64(c.planBudget(id, n))
	}
	if n.SharedMemory {
		return dev, dev
	}
	floor := c.floorOf(n)
	total := int64(-1)
	if n.SystemMiB > 0 {
		total = int64(n.SystemMiB) - floor
	}
	switch mode {
	case roomEmpty:
		return dev, total
	case roomIfEvicted:
		if facts.MemAvailableMiB <= 0 {
			return dev, total
		}
		ram = facts.MemAvailableMiB - floor + c.ourRAMOn(id)
		if total >= 0 {
			ram = min(ram, total)
		}
		return dev, ram
	}
	if facts.MemAvailableMiB > 0 {
		return dev, facts.MemAvailableMiB - floor
	}
	return dev, -1
}

// ourRAMOn is the system memory our instance holding node id uses there, as
// far as we know it: a script instance's role on that node says it (its
// ram_mib); for any other instance it is not known and counted as 0, so the
// if-evicted figure never promises memory an eviction may not free.
func (c *schedCore) ourRAMOn(id core.NodeID) int64 {
	ns := c.nodes[id]
	if ns == nil || ns.holder == "" {
		return 0
	}
	in := c.insts[ns.holder]
	if in == nil || in.script == nil {
		return 0
	}
	for _, r := range in.script.plan.Roles {
		if core.NodeID(r.Node) == id {
			return r.Needs.RAMMiB
		}
	}
	return 0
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

// budgetNeed is the part of need that counts against node n's device
// budget (the figure shown beside it): on a shared-memory node device and
// system memory are one pool, so both; on a discrete GPU the device memory
// only (system memory has its own figure, FreeRAMMiB).
func budgetNeed(n core.Node, need script.Need) int64 {
	if n.SharedMemory {
		return need.DeviceMiB + need.RAMMiB
	}
	return need.DeviceMiB
}

// shortFigures are the need and capacity of a role that does not fit
// (scriptFits said no): the one pool on a shared-memory node; on a
// discrete GPU the device figures when the device is short, else the
// system memory figures.
func shortFigures(n core.Node, need script.Need, dev, ram int64) (needMiB, capMiB int) {
	switch {
	case n.SharedMemory:
		return int(need.DeviceMiB + need.RAMMiB), int(dev)
	case need.DeviceMiB > dev:
		return int(need.DeviceMiB), int(dev)
	}
	return int(need.RAMMiB), int(ram)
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

// roleCheck is one role of a plan with its node and the node's figures.
type roleCheck struct {
	role  script.Role
	id    core.NodeID
	node  core.Node
	facts EngineNodeFacts
	// local: the role runs on the scheduler's own machine (locallaunch.go):
	// it takes no holder slot and is fitted by that machine's memory
	// budget (hostbudget.go localRoom), never by the node rules.
	local bool
}

// scriptCheck is what stops plan from running now: a refusal (refuse, the
// waiters are answered) or a reason to wait (wait), else every role with its
// node (roles, in the plan's order; roles[serve] serves) and the serving
// role's (role, id, node, facts).
type scriptCheck struct {
	refuse *Error
	// offPin: refuse is a plan whose build is not the profile's engines pin
	// (made before the pin changed); the queue runs the script again
	// instead of failing the request.
	offPin bool
	wait   string
	prof   string // the plan's profile (evictedFor)
	roles  []roleCheck
	serve  int
	role   script.Role
	id     core.NodeID
	node   core.Node
	facts  EngineNodeFacts
}

// nodes is the placement of the plan: every role's node.
func (chk scriptCheck) nodes() []core.PlacedNode {
	out := make([]core.PlacedNode, 0, len(chk.roles))
	for _, rc := range chk.roles {
		if !rc.local { // the scheduler's machine is not a placed node (gap 1a)
			out = append(out, core.PlacedNode{ID: rc.id})
		}
	}
	return out
}

// localRole is the role of the plan on the scheduler's machine, if any.
func (chk scriptCheck) localRole() (roleCheck, bool) {
	for _, rc := range chk.roles {
		if rc.local {
			return rc, true
		}
	}
	return roleCheck{}, false
}

// checkPlan applies the rules that do not depend on room: one serving role,
// one role per node, addr() only in the serving role, every node known and
// usable, the capability, never fits.
func (c *schedCore) checkPlan(p *core.Profile, plan script.Plan) scriptCheck {
	refuse := func(r Reason, format string, a ...any) scriptCheck {
		return scriptCheck{refuse: err503(r, fmt.Sprintf("profile %s: ", p.Name)+fmt.Sprintf(format, a...), queueRetryAfter)}
	}
	if len(plan.Pending) > 0 {
		// a probe of the run has no answer yet: never launched, run again
		return scriptCheck{wait: "waiting for " + strings.Join(plan.Pending, "; ")}
	}
	if len(plan.Roles) == 0 {
		return refuse(ReasonScriptRefused, "the plan has no roles")
	}
	serve := -1
	for i, r := range plan.Roles {
		if r.Serves {
			if serve >= 0 {
				return refuse(ReasonScriptRefused, "roles %s and %s both serve; exactly one role serves", plan.Roles[serve].Name, r.Name)
			}
			serve = i
		}
	}
	if serve < 0 {
		return refuse(ReasonScriptRefused, "the plan has no serving role")
	}
	onNode := map[string]string{}
	for _, r := range plan.Roles {
		if other, dup := onNode[r.Node]; dup {
			return refuse(ReasonScriptRefused, "roles %s and %s are both on node %s; a plan runs at most one role per node (an agent runs one launch at a time)",
				other, r.Name, c.nodeName(core.NodeID(r.Node)))
		}
		onNode[r.Node] = r.Name
		if !r.Serves && (addrRef.MatchString(strings.Join(r.Args, " ")) || anyEnvAddr(r.Env)) {
			return refuse(ReasonScriptRefused, "role %s uses addr() but does not serve; the roles that do not serve start together before the serving role, so only the serving role may use addr()", r.Name)
		}
		if !r.Serves && (roleKeyRef.MatchString(strings.Join(r.Args, " ")) || anyEnvRef(roleKeyRef, r.Env)) {
			return refuse(ReasonScriptRefused, "role %s uses role_key() but does not serve; only the serving role may hold another role's key", r.Name)
		}
	}
	for _, r := range plan.Roles {
		// a plan made before the profile's engines pin changed (applyConfig
		// drops such plans; this is the last check before a launch)
		if pin, ok := p.Engines[r.Engine]; ok && pin != r.Build {
			chk := refuse(ReasonScriptRefused, "role %s names engine build %s/%s, but the profile pins %s to build %s (the plan was made before the pin changed)", r.Name, r.Engine, r.Build, r.Engine, pin)
			chk.offPin = true
			return chk
		}
	}
	if c.engines != nil {
		// the script resolved its builds when it ran; one may have been
		// removed from the store since (DELETE /api/engines/...)
		for _, r := range plan.Roles {
			if _, ok := c.engines.Get(enginestore.Ref{Engine: r.Engine, Build: r.Build}); !ok {
				return refuse(ReasonScriptRefused, "role %s names engine build %s/%s, which is no longer in the engine store (removed after the script ran)", r.Name, r.Engine, r.Build)
			}
		}
	}
	ev, _ := c.view.(EngineFactsView)
	out := scriptCheck{serve: serve, prof: p.Name}
	for _, role := range plan.Roles {
		id := core.NodeID(role.Node)
		n, ok := c.nodeOrLocal(id)
		if !ok {
			return scriptCheck{wait: fmt.Sprintf("node %s of the plan is not in the view", role.Node)}
		}
		if n.Local {
			if why := c.localRoleRefusal(role, plan); why != "" {
				return refuse(ReasonNotCapable, "role %s on the scheduler's own machine (%s): %s", role.Name, c.nodeName(id), why)
			}
			if room := c.localRoleRoom(p.Name, int(role.Needs.RAMMiB), nil); room.Never {
				e := err503(ReasonDoesNotFit, fmt.Sprintf("profile %s: role %s can never fit the scheduler's own machine: %s", p.Name, role.Name, room.roleNeverWords()), 0)
				e.RetryAfter = 0 // permanent, as any does-not-fit
				e.NeedMiB, e.CapacityMiB = room.ThisMiB, max(room.CapacityMiB, 0)
				return scriptCheck{refuse: e}
			}
			out.roles = append(out.roles, roleCheck{role: role, id: id, node: n, local: true})
			continue
		}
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
		if facts.AwaitingFirstReport {
			// registered, first heartbeat not in yet: its figures are
			// unknown, not short; plan again when they come (see #86)
			return scriptCheck{wait: fmt.Sprintf("node %s has registered and has not reported its memory figures yet", c.nodeName(id))}
		}
		dev, ram := c.scriptRoom(id, n, facts, roomEmpty)
		if ok, why := scriptFits(n, role.Needs, dev, ram); !ok {
			e := err503(ReasonDoesNotFit, fmt.Sprintf("profile %s: role %s can never fit node %s, even with nothing of ours on it: %s", p.Name, role.Name, c.nodeName(id), why), 0)
			e.RetryAfter = 0 // permanent, as any does-not-fit
			e.NeedMiB, e.CapacityMiB = shortFigures(n, role.Needs, dev, ram)
			return scriptCheck{refuse: e}
		}
		out.roles = append(out.roles, roleCheck{role: role, id: id, node: n, facts: facts})
	}
	s := out.roles[serve]
	out.role, out.id, out.node, out.facts = s.role, s.id, s.node, s.facts
	return out
}

// scriptVerdict is what the roles of a plan find on their nodes now: start
// (every node free and every role fitting it), evict victims (every node
// free and fitting or held by an evictable instance), or wait (why; held
// names the holders that cannot be evicted yet). Nothing is held or evicted
// unless every role can have its node: all fit or nothing starts.
type scriptVerdict struct {
	start   bool
	victims []string
	wait    string
	held    []string
}

func (c *schedCore) scriptVerdict(chk scriptCheck, clock time.Duration) scriptVerdict {
	v := c.scriptNodeVerdict(chk, clock)
	if v.wait != "" {
		return v
	}
	if rc, ok := chk.localRole(); ok {
		room := c.localRoleRoom("", int(rc.role.Needs.RAMMiB), v.victims)
		switch {
		case room.Unchecked != "":
			return scriptVerdict{wait: fmt.Sprintf("role %s on the scheduler's own machine: %s; it will NOT start until a real memory limit can be read there", rc.role.Name, room.Unchecked)}
		case !room.Known:
			c.noteNotChecked(room)
		case !room.Fits:
			hv := c.hostVictims(room, slices.Concat(v.victims, c.evictedFor(chk.prof)), clock)
			if hv == nil {
				return scriptVerdict{wait: fmt.Sprintf("role %s on the scheduler's own machine: %s; nothing hosted there is idle to unload: it will NOT start until memory frees on %s",
					rc.role.Name, room.roleShortWords(), room.Machine)}
			}
			for _, name := range hv {
				if !slices.Contains(v.victims, name) {
					v.victims = append(v.victims, name)
				}
			}
			c.log.Info("idle models unloaded first for a role on the scheduler's machine", "role", rc.role.Name, "unload", hv, "detail", room.roleShortWords())
		}
	}
	v.start = len(v.victims) == 0
	return v
}

// evictedFor lists the profiles already stopped for profile's waiting entry.
// The entry does not evict them again: without this, a model that is asked
// for again would be stopped over and over for a load that does not fit (#116).
func (c *schedCore) evictedFor(profile string) []string {
	if e := c.entries[profile]; e != nil {
		return e.evicted
	}
	return nil
}

// scriptNodeVerdict is scriptVerdict for the roles on nodes.
func (c *schedCore) scriptNodeVerdict(chk scriptCheck, clock time.Duration) scriptVerdict {
	var v scriptVerdict
	for _, rc := range chk.roles {
		if rc.local {
			continue
		}
		id := rc.id
		if c.isFree(id) {
			dev, ram := c.scriptRoom(id, rc.node, rc.facts, roomNow)
			if ok, why := scriptFits(rc.node, rc.role.Needs, dev, ram); !ok {
				if len(chk.roles) == 1 {
					return scriptVerdict{wait: fmt.Sprintf("node %s: %s", c.nodeName(id), why)}
				}
				return scriptVerdict{wait: fmt.Sprintf("role %s on node %s: %s", rc.role.Name, c.nodeName(id), why)}
			}
			continue
		}
		ns := c.ns(id)
		if ns.holder != "" && ns.claim == "" && ns.settle == setNone {
			// no_auto_nodes: a role on an automatic node never evicts an
			// instance that also runs on a no_auto node (as for any
			// automatic profile, queue.go evictables). A role on a no_auto
			// node was named by the script (fleet.nodes never lists one),
			// so it may evict there, as a force_nodes profile may.
			if in := c.insts[ns.holder]; in != nil && !c.noAuto(rc.node) && c.runsOnNoAuto(in) {
				return scriptVerdict{wait: fmt.Sprintf("node %s is held by %s, which also runs on a no_auto node; only a profile or script that names that node may evict it", c.nodeName(id), ns.holder), held: []string{ns.holder}}
			}
			if slices.Contains(c.evictedFor(chk.prof), ns.holder) {
				return scriptVerdict{wait: fmt.Sprintf("node %s is held by %s, which was already evicted once for this request and is not evicted again: needs %d MiB, %d MiB free",
					c.nodeName(id), ns.holder, budgetNeed(rc.node, rc.role.Needs), max(c.liveBudget(id, rc.node), 0)), held: []string{ns.holder}}
			}
			if in := c.insts[ns.holder]; in != nil && in.victimOf == "" && c.evictable(in, clock) {
				// Evict only for room the eviction gives: memory used by
				// something that is not ours stays used, and evicting for
				// nothing would leave the request waiting out queue_timeout.
				dev, ram := c.scriptRoom(id, rc.node, rc.facts, roomIfEvicted)
				if ok, why := scriptFits(rc.node, rc.role.Needs, dev, ram); !ok {
					return scriptVerdict{wait: fmt.Sprintf("node %s: evicting %s would not make room: %s", c.nodeName(id), ns.holder, why)}
				}
				if !slices.Contains(v.victims, in.prof.Name) {
					v.victims = append(v.victims, in.prof.Name)
				}
				continue
			}
			return scriptVerdict{wait: fmt.Sprintf("node %s is held by %s, which cannot be evicted yet", c.nodeName(id), ns.holder), held: []string{ns.holder}}
		}
		return scriptVerdict{wait: fmt.Sprintf("node %s is not free (%s)", c.nodeName(id), c.notFreeWhy(id))}
	}
	v.start = len(v.victims) == 0
	return v
}

var (
	addrRef    = regexp.MustCompile(`\{addr:[^{}]*\}`)
	roleKeyRef = regexp.MustCompile(`\{key:[^{}]*\}`)
)

func anyEnvAddr(env map[string]string) bool { return anyEnvRef(addrRef, env) }

func anyEnvRef(re *regexp.Regexp, env map[string]string) bool {
	for _, v := range env {
		if re.MatchString(v) {
			return true
		}
	}
	return false
}

// scriptPlan returns e's plan. A waiting entry's plan older than
// scriptReplan is run again (the facts it chose from may have changed); the
// old plan is used until the new one comes, unless it is stale (a
// measurement it read has changed: its needs may be too small). It reports
// false while there is no plan to use (the first run, or the run after a
// stale plan, is under way).
func (c *schedCore) scriptPlan(e *entry) (*scriptRun, bool) {
	r := e.script
	have := r != nil && !r.stale && (r.plan != nil || r.err != nil)
	if r != nil && (r.running || have && c.now.Sub(r.at) < scriptReplan) {
		return r, have
	}
	if r == nil {
		r = &scriptRun{}
		e.script = r
	}
	r.gen, r.running, r.from = c.next(), true, c.now
	r.pending = c.scriptPlaceInput(e.prof, e.clock, c.scriptNodes())
	c.effects = append(c.effects, effScriptRun{profile: e.prof.Name, gen: r.gen, src: e.prof.Script, req: scriptRequestOf(e.prof, c.cfg), nodes: c.scriptHostNodes(),
		measures: c.measureSnapshot(), place: r.pending})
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
	r.running, r.at, r.took, r.reads, r.stale = false, c.now, ev.took, ev.reads, false
	r.place, r.pending = r.pending, nil
	r.notNowWhy, r.notNowNode, r.leftNode = "", "", ""
	c.checkMeasureReads(e) // measure.go: a row it read changed meanwhile
	if ev.err != nil {
		r.plan, r.err = nil, ev.err
		if id, ok := notNowNode(ev.err); ok {
			r.notNowNode = id
			r.notNowWhy, _, _ = c.scriptNodeState(id)
		}
		r.leftNode = c.leftNamed(ev.err)
	} else {
		pl := ev.plan
		r.plan, r.err = &pl, nil
		c.warnLongReady(e, pl)
	}
	c.changed = true
}

// longReadyWarn is the ready timeout past which a plan gets a WARN: a
// sanity line, not a cap (Go's load timeout has none, and a cap would
// break parity with it). A typo such as a tiny link speed in a timeout
// formula would otherwise hold a hung launch's nodes and stop every queue
// clock for that long.
const longReadyWarn = 24 * 60 * 60

// warnLongReady logs one WARN per entry and value when the longest ready
// timeout of pl (the plan's or a role's own) passes longReadyWarn.
func (c *schedCore) warnLongReady(e *entry, pl script.Plan) {
	longest := pl.ReadyTimeoutS
	for _, r := range pl.Roles {
		longest = max(longest, pl.ReadyTimeoutOf(r))
	}
	if longest <= longReadyWarn || e.longReadyLogged == longest {
		return
	}
	e.longReadyLogged = longest
	c.log.Warn("script plan ready timeout is over a day", "profile", e.prof.Name, "ready_timeout_s", longest,
		"hint", "a launch that hangs holds its nodes, and stops every queue clock, this long")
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
	if c.meas.endPending[p.Name] > 0 {
		// measure.go: an ended instance's on_end is still reading its log;
		// its result may raise what this load needs
		c.scriptTimeout(e, "the last instance's on_end is reading its log")
		return
	}
	r, ok := c.scriptPlan(e)
	if !ok {
		c.scriptTimeout(e, "the profile script is running")
		return
	}
	turn := e.turnAt
	e.turnAt = timeZero // olderScriptsFirst sets it again while e waits its turn
	defer func() {      // judged against a result: no longer arrivals
		for _, w := range e.waiters {
			w.scriptJudged = true
		}
	}()
	if r.err != nil {
		if c.scriptWait(e, r) || c.scriptNotNow(e, r) || c.scriptLeftWait(e, r) {
			return
		}
		c.refuseScript(e, scriptErr(p, r.err), r)
		return
	}
	chk := c.checkPlan(p, *r.plan)
	if chk.offPin {
		// a plan for an older pin: run the script again rather than fail
		// the waiters (applyConfig normally drops such a plan first)
		c.log.Warn("script plan dropped: not the profile's pinned build", "profile", p.Name, "message", chk.refuse.Message)
		e.script = nil
		c.scriptPlan(e)
		c.scriptTimeout(e, "the profile script is running")
		return
	}
	if chk.refuse != nil {
		c.refuseScript(e, chk.refuse, r)
		return
	}
	if chk.wait != "" {
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+chk.wait)
		c.scriptTimeout(e, chk.wait)
		return
	}
	for _, rc := range chk.roles {
		if c.pausedNode(rc.node) && c.refusePausedArrivals(e, rc.id, r) {
			return
		}
	}
	v := c.scriptVerdict(chk, e.clock)
	if v.wait == "" && c.olderScriptsFirst(e, turn) { // script_queueorder.go
		const why = "the script of an older request is asked first"
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+why)
		c.scriptTimeout(e, why)
		return
	}
	switch {
	case v.start:
		if why := c.scriptRefit(r, chk); why != "" {
			c.noteHeld(e, heldNoPlan, nil, heldPrefix+why)
			c.scriptTimeout(e, why)
			return
		}
		c.deleteEntry(e)
		c.startScript(e, *r.plan, chk)
	case v.wait != "" && len(v.held) > 0:
		c.noteHeld(e, heldNoEvictable, v.held, heldPrefix+v.wait)
		c.scriptTimeout(e, v.wait)
	case v.wait != "":
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+v.wait)
		c.scriptTimeout(e, v.wait)
	default:
		c.claimFor(e, chk.nodes(), v.victims, "") // every role's node, the free ones too
	}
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
		if ps := c.proj.passes[ns.projecting]; ps != nil && ps.helper {
			return "a probe's helpers run there"
		}
		return "a projection pass runs there"
	}
	return "it takes no new load now"
}

// scriptStartOnClaim starts a script load on its claimed nodes once the
// victims are gone; false when it does not fit there (the claim is dropped).
func (c *schedCore) scriptStartOnClaim(e *entry) bool {
	r := e.script
	if r == nil || r.plan == nil {
		c.dropClaim(e)
		return false
	}
	if r.stale {
		c.scriptPlan(e) // keep the claim; start from the new plan when it comes
		return true
	}
	chk := c.checkPlan(e.prof, *r.plan)
	if chk.refuse != nil || chk.wait != "" || !sameNodeSet(e.claim, chk.nodes()) {
		c.dropClaim(e)
		return false
	}
	if lr, ok := chk.localRole(); ok {
		if room := c.localRoleRoom(e.prof.Name, int(lr.role.Needs.RAMMiB), nil); room.Unchecked != "" || room.Known && !room.Fits {
			// the victims are gone but the reading may not show it yet:
			// decide again on the next figures (a new claim if needed)
			if room.Unchecked != "" {
				c.log.Info("the scheduler's machine cannot be checked for the script role; claim dropped", "profile", e.prof.Name, "role", lr.role.Name, "detail", room.Unchecked)
			} else {
				c.log.Info("the scheduler's machine has no room yet for the script role; claim dropped", "profile", e.prof.Name, "role", lr.role.Name, "detail", room.roleShortWords())
			}
			c.dropClaim(e)
			return false
		}
	}
	if c.anyJustReleased(core.Placement{Nodes: claimNodes(e.claim)}) {
		for _, rc := range chk.roles {
			if rc.local {
				continue
			}
			dev, ram := c.scriptRoom(rc.id, rc.node, rc.facts, roomNow)
			if ok, _ := scriptFits(rc.node, rc.role.Needs, dev, ram); !ok {
				return true // the release may not show yet: decide on the next figures
			}
		}
	}
	for _, rc := range chk.roles {
		if rc.local {
			continue
		}
		dev, ram := c.scriptRoom(rc.id, rc.node, rc.facts, roomNow)
		if ok, why := scriptFits(rc.node, rc.role.Needs, dev, ram); !ok {
			// taken by something else for now: not the node's empty size (#116)
			c.log.Info("claimed node no longer fits the script plan; claim dropped", "profile", e.prof.Name, "node", rc.id, "role", rc.role.Name, "why", why)
			c.dropClaim(e)
			return false
		}
	}
	if why := c.scriptRefit(r, chk); why != "" {
		c.log.Info("claimed nodes no longer hold the placement the script asked for; claim dropped", "profile", e.prof.Name, "why", why)
		c.dropClaim(e)
		return false
	}
	c.dropClaim(e)
	c.deleteEntry(e)
	c.startScript(e, *r.plan, chk)
	return true
}

// sameNodeSet: ids and nodes name the same nodes.
func sameNodeSet(ids []core.NodeID, nodes []core.PlacedNode) bool {
	if len(ids) != len(nodes) {
		return false
	}
	for _, n := range nodes {
		if !slices.Contains(ids, n.ID) {
			return false
		}
	}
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
		rd := map[string]any{"name": r.Name, "node": r.Node, "engine": r.Engine, "build": r.Build, "runtime": r.Runtime,
			"program": r.Program, "image": r.Image, "needs": map[string]any{"device_mib": r.Needs.DeviceMiB, "ram_mib": r.Needs.RAMMiB}, "serves": r.Serves}
		if r.Files != nil { // the role's own list; else the plan's files
			rd["files"] = r.Files
		}
		if r.ReadyTimeoutS > 0 {
			rd["ready_timeout_s"] = r.ReadyTimeoutS
		}
		roles = append(roles, rd)
	}
	return map[string]any{"api": p.API, "keep": p.Keep, "health": p.Health, "ready_timeout_s": p.ReadyTimeoutS, "roles": roles, "files": p.Files}
}

// startScript holds every role's node and creates the instance, then starts
// the roles that do not serve (effLaunchWorkers) or, with one role, the
// serving role (effStart). e is the entry it was started for (deleted).
func (c *schedCore) startScript(e *entry, plan script.Plan, chk scriptCheck) {
	p := e.prof
	if c.insts[p.Name] != nil {
		panic(fmt.Sprintf("scheduler: second instance for %s", p.Name))
	}
	nodes := make([]core.PlacedNode, 0, len(chk.roles))
	budgets := make([]int, 0, len(chk.roles))
	ids := make([]string, 0, len(chk.roles))
	need := 0
	local := false
	for _, rc := range chk.roles {
		need += int(budgetNeed(rc.node, rc.role.Needs))
		if rc.local { // no holder slot, no placed node (gap 1a)
			local = true
			continue
		}
		b := c.liveBudget(rc.id, rc.node)
		nodes = append(nodes, core.PlacedNode{ID: rc.id, BudgetMiB: b})
		budgets = append(budgets, b)
		ids = append(ids, string(rc.id))
	}
	pl := core.Placement{Nodes: nodes, Host: chk.id}
	if local {
		pl.Host = "" // the serving role is on the scheduler's machine, which is not placed
	}
	in := &inst{iid: c.next(), prof: p, state: stStarting, phase: phLaunching, placement: pl,
		created: c.now, waiters: e.waiters, entryCreated: e.created, entrySeq: e.seq, entryClock: e.clock,
		gone: make(chan struct{}), cutBy: new(atomic.Pointer[Error]), script: &scriptInst{plan: plan, role: chk.role, need: need, local: local}}
	in.key = instanceKey(c.now, in.iid)
	for _, w := range e.waiters {
		if w.benchRun != "" {
			in.benchRun = w.benchRun
			break
		}
	}
	for _, pn := range nodes {
		ns := c.ns(pn.ID)
		switch {
		case ns.holder != "":
			panic(fmt.Sprintf("scheduler: node %s placed for %s but held by %s", pn.ID, p.Name, ns.holder))
		case ns.claim != "" && ns.claim != p.Name:
			panic(fmt.Sprintf("scheduler: node %s placed for %s but claimed by %s", pn.ID, p.Name, ns.claim))
		}
	}
	in.baseFree = map[core.NodeID]int{}
	for _, pn := range nodes {
		ns := c.ns(pn.ID)
		ns.holder, ns.claim, ns.heldChanged = p.Name, "", c.now
		if raw, ok := c.raw[pn.ID]; ok && !raw.FreeUnknown {
			in.baseFree[pn.ID] = raw.FreeMiB // trackPeaks measures what the node gives up for it
		}
	}
	c.insts[p.Name] = in
	c.changed = true
	c.emitState(in, RunningStarting)
	role := chk.role
	c.log.Info("placement chosen", "profile", p.Name, "nodes", ids, "budgets", budgets, "need_mib", need,
		"engine", role.Engine, "build", role.Build, "runtime", role.Runtime, "device_mib", role.Needs.DeviceMiB, "ram_mib", role.Needs.RAMMiB,
		"roles", len(chk.roles), "api", plan.API, "waiters", len(in.waiters))
	c.historyPlacement(in, budgets, need, false) // trace.go: with the plan
	// the serving role's ready timeout: its own, else the plan's
	in.loadTimeout = time.Duration(max(plan.ReadyTimeoutOf(chk.role), 1)) * time.Second
	if len(chk.roles) > 1 {
		c.launchScriptRoles(in, chk)
		return
	}
	c.startScriptServing(in)
}

// genericSpec is the generic launch of role on node n, and the launch's
// min_mem_available_mib: the node's watchdog floor plus the role's system
// need (and its device need on a shared-memory node). The serving role's
// health path is its own, else the plan's; another role's is its own, else
// none (ready when its port takes a connection). Its model files are its
// own role(files=), else the plan's.
func (c *schedCore) genericSpec(plan script.Plan, role script.Role, n core.Node) (agentproto.GenericSpec, int64) {
	minAvail := c.floorOf(n) + role.Needs.RAMMiB
	if n.SharedMemory {
		minAvail += role.Needs.DeviceMiB
	}
	files := slices.Clone(plan.FilesOf(role))
	if files == nil {
		files = []string{}
	}
	health := role.Health
	if health == "" && role.Serves {
		health = plan.Health
	}
	return agentproto.GenericSpec{Engine: role.Engine, Build: role.Build, Runtime: role.Runtime, Program: role.Program, Image: role.Image,
		Args: slices.Clone(role.Args), Env: cloneEnv(role.Env), HealthPath: health,
		ExpectMiB: role.Needs.DeviceMiB, ExpectRAMMiB: role.Needs.RAMMiB, ShmMiB: role.ShmMiB, APIKey: newAPIKey(), Files: files}, minAvail
}

// launchScriptRoles starts the roles of in's plan that do not serve, together,
// as the load's worker launches (agents.go); workersLaunched hands their
// addresses to scriptRolesReady.
func (c *schedCore) launchScriptRoles(in *inst, chk scriptCheck) {
	in.phase = phWorkers
	in.workers = true
	plan := in.script.plan
	spec := WorkerLaunchSpec{IID: in.iid, Profile: in.prof.Name, InstanceKey: in.key, Label: in.prof.Name,
		StartTimeout: time.Duration(max(plan.ReadyTimeoutS, 1)) * time.Second}
	var names []string
	for i, rc := range chk.roles {
		if i == chk.serve {
			continue
		}
		g, minAvail := c.genericSpec(in.script.plan, rc.role, rc.node)
		if in.script.keys == nil {
			in.script.keys = map[string]string{}
		}
		in.script.keys[rc.role.Name] = g.APIKey    // for {key:<role>} in the serving role's env
		c.keys.put(in.iid, rc.role.Name, g.APIKey) // keymask.go: the log relay masks it
		wt := WorkerTarget{Node: rc.id, MinMemAvailableMiB: minAvail, Generic: &g, Role: rc.role.Name}
		if rc.role.ReadyTimeoutS > 0 { // its own; else the plan's (spec.StartTimeout)
			wt.StartTimeout = time.Duration(rc.role.ReadyTimeoutS) * time.Second
		}
		spec.Workers = append(spec.Workers, wt)
		names = append(names, rc.role.Name)
	}
	c.log.Info("starting script roles", "profile", in.prof.Name, "roles", names, "then", chk.role.Name)
	c.effects = append(c.effects, effLaunchWorkers{spec: spec})
}

// scriptRolesReady takes the ready roles' addresses and starts the serving
// role with them.
func (c *schedCore) scriptRolesReady(in *inst, res WorkerResult) {
	in.launchIDs = res.LaunchIDs
	addrs := map[string]string{}
	for _, r := range in.script.plan.Roles {
		if a, ok := res.Addrs[core.NodeID(r.Node)]; ok && !r.Serves {
			addrs[r.Name] = a
		}
	}
	in.script.addrs = addrs
	c.log.Info("script roles ready", "profile", in.prof.Name, "roles", len(addrs))
	c.startScriptServing(in)
}

// startScriptServing sends the serving role's generic launch, with
// {addr:<role>} filled in from the ready roles.
func (c *schedCore) startScriptServing(in *inst) {
	p := in.prof
	role := in.script.role
	var err error
	if role.Args, role.Env, err = fillAddrs(role, in.script.addrs, in.script.keys); err != nil {
		c.failLoad(in, err.Error(), nil, false)
		return
	}
	id := core.NodeID(role.Node)
	n, _ := c.nodeOrLocal(id)
	g, minAvail := c.genericSpec(in.script.plan, role, n)
	if in.script.keys == nil {
		in.script.keys = map[string]string{}
	}
	in.script.keys[role.Name] = g.APIKey // masked out of agent text too (keymask.go)
	c.keys.put(in.iid, role.Name, g.APIKey)
	spec := GenericLaunchSpec{IID: in.iid, Profile: p.Name, InstanceKey: in.key, Label: p.Name + " (" + role.Engine + "/" + role.Build + ")",
		Node: id, Role: role.Name, Local: in.script.local, MinMemAvailableMiB: minAvail, Spec: g, MaskKeys: maps.Clone(in.script.keys)}
	spec.LogFilter = c.scriptLogFilter(in) // measure.go
	in.phase = phLaunching
	c.log.Info("starting generic launch", "profile", p.Name, "node", id, "role", role.Name, "engine", role.Engine, "build", role.Build, "runtime", role.Runtime)
	c.effects = append(c.effects, effStart{iid: in.iid, generic: &spec})
}

// fillAddrs replaces {addr:<role>} in role's args and env values with the
// roles' addresses, and {key:<role>} in its env values with the roles'
// per-launch keys (the runtime allows {key:<role>} only there); a role
// with no address or key is an error. A {key:<role>} left in args is
// refused here too, so no key ever reaches a command line.
func fillAddrs(role script.Role, addrs, keys map[string]string) ([]string, map[string]string, error) {
	var missing, missingKey string
	fill := func(s string) string {
		return addrRef.ReplaceAllStringFunc(s, func(tok string) string {
			name := strings.TrimSuffix(strings.TrimPrefix(tok, "{addr:"), "}")
			a, ok := addrs[name]
			if !ok {
				missing = name
				return tok
			}
			return a
		})
	}
	args := make([]string, len(role.Args))
	for i, a := range role.Args {
		if roleKeyRef.MatchString(a) {
			return nil, nil, fmt.Errorf("role %s: args[%d] holds another role's key; only env may", role.Name, i)
		}
		args[i] = fill(a)
	}
	env := make(map[string]string, len(role.Env))
	for k, v := range role.Env {
		env[k] = roleKeyRef.ReplaceAllStringFunc(fill(v), func(tok string) string {
			name := strings.TrimSuffix(strings.TrimPrefix(tok, "{key:"), "}")
			key, ok := keys[name]
			if !ok || key == "" {
				missingKey = name
				return tok
			}
			return key
		})
	}
	if missing != "" {
		return nil, nil, fmt.Errorf("role %s uses addr(%q), but that role reported no address", role.Name, missing)
	}
	if missingKey != "" {
		return nil, nil, fmt.Errorf("role %s uses role_key(%q), but that role was not launched with a key", role.Name, missingKey)
	}
	return args, env, nil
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
// core see it (status lines, logs): the sum of its instance's roles, else
// the queued plan's, else 0. Fit decisions on script loads never use it
// (scriptFits does).
func (c *schedCore) scriptNeedInfo(p *core.Profile) NeedInfo {
	var roles []script.Role
	if in := c.insts[p.Name]; in != nil && in.script != nil {
		roles = in.script.plan.Roles
	} else if e := c.entries[p.Name]; e != nil && e.script != nil && e.script.plan != nil {
		roles = e.script.plan.Roles
	}
	var base int64
	for _, r := range roles { // every role: the plan's whole need, device and system memory
		base += r.Needs.DeviceMiB + r.Needs.RAMMiB
	}
	info := NeedInfo{Source: NeedScript, BaseMiB: int(base)}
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
		// The serving role's peak is the serving node's, filed under that
		// node's kind; each other role's is its own node's, filed under its
		// node's kind and its role name, never under the serving node.
		in.script.peak = max(in.script.peak, in.cyclePeak[in.placement.Host])
		if in.script.peak > 0 {
			k := scriptPeakKey(in.prof.Name, c.kinds[in.placement.Host], in.script.role.Build)
			c.scriptPeaks[k] = max(c.scriptPeaks[k], in.script.peak)
		}
		for _, r := range in.script.plan.Roles {
			id := core.NodeID(r.Node)
			if r.Name == in.script.role.Name || id == in.placement.Host || in.cyclePeak[id] <= 0 {
				continue
			}
			k := scriptPeakKey(in.prof.Name+"/"+r.Name, c.kinds[id], r.Build)
			c.scriptPeaks[k] = max(c.scriptPeaks[k], in.cyclePeak[id])
		}
	}
}

// scriptPeakKey keys a measured peak: profile, node kind, build. A role
// that does not serve is keyed "<profile>/<role>" (noteScriptPeaks).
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
	// Health is the role's own health path, if the plan gives one.
	Health string `view:"omitempty"`
	Serves bool
	// Files are the model files this role's launch gets (its own
	// role(files=), else the plan's), and ReadyTimeoutS its ready timeout
	// (its own role(ready_timeout_s=), else the plan's): the role wins.
	Files         []string
	ReadyTimeoutS int
	// Addr is the host:port a role that does not serve reported once ready
	// (status; what {addr:<role>} became in the serving role).
	Addr string `view:"omitempty"`
	// FreeDeviceMiB and FreeRAMMiB are what its node has for it now (plan),
	// FreeRAMMiB -1 when not known; Fits and Why the fit check.
	FreeDeviceMiB int64  `view:"omitempty"`
	FreeRAMMiB    int64  `view:"omitempty"`
	Fits          bool   `view:"omitempty"`
	Why           string `view:"omitempty"`
	// Measurement is the role's measurement row, if there is one
	// (measureview.go).
	Measurement *MeasurementView `view:"omitempty"`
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
	// Engines are the builds the profile pins (core.Profile.Engines), shown
	// so a plan check says which build the library came from.
	Engines map[string]string `view:"omitempty"`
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
	// MeasureKey is the key of the plan's measurements; each role's row is
	// in its Measurement (measureview.go).
	MeasureKey string `view:"omitempty"`
	// RequestDefaults and Usage are the plan's request_defaults and usage
	// mapping (wire.go), the OpenAI places included; absent when the plan
	// has none.
	RequestDefaults map[string]bool     `view:"omitempty"`
	Usage           map[string][]string `view:"omitempty"`
}

func roleView(c *schedCore, p script.Plan, r script.Role) ScriptRoleView {
	files := slices.Clone(p.FilesOf(r))
	if files == nil {
		files = []string{}
	}
	return ScriptRoleView{Name: r.Name, Node: r.Node, NodeName: c.nodeName(core.NodeID(r.Node)), Engine: r.Engine, Build: r.Build, Runtime: r.Runtime,
		Program: r.Program, Image: r.Image, Args: slices.Clone(r.Args), Env: cloneEnv(r.Env), DeviceMiB: r.Needs.DeviceMiB, RAMMiB: r.Needs.RAMMiB, ShmMiB: r.ShmMiB,
		Health: r.Health, Serves: r.Serves, Files: files, ReadyTimeoutS: p.ReadyTimeoutOf(r)}
}

func planView(c *schedCore, p script.Plan) *ScriptView {
	v := &ScriptView{API: p.API, Keep: p.Keep, Health: p.Health, ReadyTimeoutS: p.ReadyTimeoutS, Files: slices.Clone(p.Files)}
	v.RequestDefaults, v.Usage = p.RequestDefaults.Map(), p.Usage.Map()
	for _, r := range p.Roles {
		v.Roles = append(v.Roles, roleView(c, p, r))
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
	c.viewMeasurements(v, in.prof, in.script.plan) // measureview.go
	v.Engines = maps.Clone(in.prof.Engines)
	for i := range v.Roles {
		v.Roles[i].Addr = in.script.addrs[v.Roles[i].Name]
	}
	v.MeasuredPeakMiB = in.script.peak
	v.KnownPeakMiB = c.scriptPeaks[scriptPeakKey(in.prof.Name, c.kinds[in.placement.Host], in.script.role.Build)]
	return v
}

// scriptHost is where the serving role of in runs, as a plan report says
// it: on a node (core.HostNode and that node), or on the scheduler's own
// machine (core.HostServer and no node), as a kind llama host: server plan
// and the instance's own status (memberRoles) say it. The scheduler's
// machine is not a registered node, so it is never a HostNode or a
// placement entry; the script view (Roles) still shows the role there.
func scriptHost(in *inst) (string, core.NodeID) {
	if in.script != nil && in.script.local {
		return core.HostServer, ""
	}
	return core.HostNode, in.placement.Host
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
		r.Host, r.HostNode = scriptHost(in)
		r.Script = c.instScriptView(in)
		if in.script != nil {
			r.LoadedNeedMiB = in.script.need
		}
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
	return c.scriptJudge(p, plan, runErr, took)
}

// scriptJudge is what the queue would do now with a script run's plan or
// error, whatever is loaded or backed off under p's name.
func (c *schedCore) scriptJudge(p *core.Profile, plan *script.Plan, runErr error, took time.Duration) PlanReport {
	r := PlanReport{Profile: p.Name, Host: core.HostNode}
	if runErr != nil {
		r.Action, r.Reason = PlanReject, scriptErr(p, runErr).Message
		if why, ok := scriptWaits(runErr); ok {
			r.Action, r.Reason = PlanQueue, why // fleet.wait(msg): scriptwait.go
		} else if act, why, ok := c.planNotNow(p, runErr); ok {
			r.Action, r.Reason = act, why // a wait or a node's refusal, never "the script failed"
		}
		r.Script = &ScriptView{Error: scriptErrorView(runErr), RunMS: took.Milliseconds(), Engines: maps.Clone(p.Engines)}
		return r
	}
	r.Script = planView(c, *plan)
	c.viewMeasurements(r.Script, p, *plan) // measureview.go
	r.Script.RunMS = took.Milliseconds()
	r.Script.Engines = maps.Clone(p.Engines)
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
	if chk.roles[chk.serve].local { // as scriptHost: host: server, the machine is no placement entry
		r.Host, r.HostNode = core.HostServer, ""
	}
	for i, rc := range chk.roles {
		r.NeedMiB += int(budgetNeed(rc.node, rc.role.Needs)) // beside the device budgets; RAM is per role
		if rc.local {
			room := c.localRoleRoom(p.Name, int(rc.role.Needs.RAMMiB), nil)
			r.HostRoom = &room
			rv := &r.Script.Roles[i]
			rv.FreeRAMMiB, rv.Fits = int64(room.BudgetMiB-room.HeldMiB), room.Unchecked == "" && (!room.Known || room.Fits)
			if room.Unchecked != "" {
				rv.FreeRAMMiB, rv.Why = -1, room.Unchecked
			} else if !room.Known {
				rv.FreeRAMMiB = -1
			} else if !room.Fits {
				rv.Why = room.roleShortWords()
			}
			continue // not a placement entry: the machine is not a registered node (scriptHost)
		}
		mode := roomNow
		if !c.isFree(rc.id) {
			mode = roomIfEvicted
		}
		dev, ram := c.scriptRoom(rc.id, rc.node, rc.facts, mode)
		ok, why := scriptFits(rc.node, rc.role.Needs, dev, ram)
		rv := &r.Script.Roles[i] // planView keeps the plan's order, as chk.roles does
		rv.FreeDeviceMiB, rv.FreeRAMMiB, rv.Fits, rv.Why = dev, ram, ok, why
		role, share := RoleHelper, 0.0
		if i == chk.serve {
			role, share = RoleHost, 1
		}
		r.Placement = append(r.Placement, PlacedNodeStatus{ID: rc.id, BudgetMiB: int(dev), Role: role, Share: share})
	}
	r.FitNeedMiB, r.NeedBasis, r.Measured = r.NeedMiB, string(NeedScript), true
	r.Script.KnownPeakMiB = c.scriptPeaks[scriptPeakKey(p.Name, c.kinds[id], chk.role.Build)]
	v := c.scriptVerdict(chk, time.Hour)
	switch {
	case v.start:
		r.Action = PlanStart
	case v.wait != "":
		r.Action, r.Reason = PlanQueue, v.wait
	default:
		r.Action = PlanEvict
		for _, name := range v.victims {
			r.Victims = append(r.Victims, PlanVictim{Profile: name, Busy: c.insts[name].inFlight > 0})
		}
	}
	return r
}

// scriptPlanReport is Plan for a script profile: the facts are read on the
// loop, the script runs here (off the loop, bounded by its limits), and the
// plan is judged on the loop again.
func (s *Scheduler) scriptPlanReport(ctx context.Context, p *core.Profile) (PlanReport, error) {
	type facts struct {
		nodes    []script.NodeFacts
		place    *placeInput
		measures measureSnap
		inst     bool
		req      script.Request
	}
	f, err := askRead(s, ctx, "script facts of "+p.Name, func(c *schedCore) facts {
		return facts{nodes: c.scriptHostNodes(), place: c.scriptPlaceInput(p, 0, c.scriptNodes()), measures: c.measureSnapshot(), inst: c.insts[p.Name] != nil, req: scriptRequestOf(p, c.cfg)}
	})
	if err != nil {
		return PlanReport{}, err
	}
	var plan *script.Plan
	var runErr error
	var took time.Duration
	if !f.inst {
		t0 := time.Now()
		pl, _, err := s.runScript(ctx, p.Script, f.req, f.nodes, f.measures, f.place)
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

// runScript runs a profile script against nodes, the measurements ms and
// the fleet.place facts place (off the loop); it returns the measurements
// the script read. A plan's run, which never starts probe helpers.
func (s *Scheduler) runScript(ctx context.Context, src string, req script.Request, nodes []script.NodeFacts, ms measureSnap, place *placeInput) (script.Plan, measureReads, error) {
	return s.runScriptAs(ctx, src, req, nodes, ms, place, false)
}

// runScriptAs is runScript; mayStart: a request's run, which may start probe
// helpers (probehelpers.go).
func (s *Scheduler) runScriptAs(ctx context.Context, src string, req script.Request, nodes []script.NodeFacts, ms measureSnap, place *placeInput, mayStart bool) (script.Plan, measureReads, error) {
	reads := &readLog{}
	h := runHost{nodes: nodes, shared: s.scriptHost, place: place, s: s, mayStart: mayStart, profile: req.Profile, measures: ms, reads: reads}
	pl, err := script.Run(withProbeScope(ctx, src), src, req, h, s.opts.Scripts.Limits)
	return pl, reads.take(), err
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
		plan, reads, err := s.runScriptAs(ctx, ef.src, ef.req, ef.nodes, ef.measures, ef.place, true)
		if err == nil {
			s.noteFamily(ef.profile, plan.API)
		}
		s.post(context.Background(), evScriptPlanned{profile: ef.profile, gen: ef.gen, plan: plan, err: err, took: time.Since(t0), reads: reads})
	}, func(p any) {
		s.post(context.Background(), evScriptPlanned{profile: ef.profile, gen: ef.gen, err: internalErr(p)})
	})
}

// startGeneric starts a generic launch through the WorkerLauncher.
func (s *Scheduler) startGeneric(ctx context.Context, spec GenericLaunchSpec) (instance.Child, error) {
	if spec.Local {
		if s.opts.Local == nil {
			return nil, fmt.Errorf("%s: this scheduler runs no roles on its own machine", ReasonNotCapable)
		}
		return s.opts.Local.StartGeneric(ctx, spec)
	}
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

// pinErr refuses a load of p on chosen nodes: a script chooses its own (it
// may read req.options for a node name), a command runs on the scheduler's
// machine.
func pinErr(p *core.Profile) *Error {
	if !isScript(p) {
		return badScoped("profile %s is a %s profile: it runs on the scheduler's machine, so it cannot be loaded on chosen nodes", p.Name, p.Kind)
	}
	return &Error{Status: http.StatusBadRequest, Reason: ReasonScriptRefused,
		Message: fmt.Sprintf("profile %s is a script profile: its script chooses the nodes, so it cannot be loaded on chosen ones", p.Name)}
}

// runsOnNoAuto: in runs on a node of no_auto_nodes (onNoAuto for an
// automatic profile, which a script role on an automatic node is).
func (c *schedCore) runsOnNoAuto(in *inst) bool {
	for _, pn := range in.placement.Nodes {
		if n, ok := c.node(pn.ID); ok && c.noAuto(n) {
			return true
		}
	}
	return false
}
