package scheduler

import (
	"log/slog"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fleet"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

// Fixed policy values from the design that are not configurable.
const (
	quarantineBase   = 30 * time.Second // 8.4
	quarantineMax    = 10 * time.Minute
	backoffBase      = 60 * time.Second // 8.4
	backoffMax       = 10 * time.Minute
	nodeLossAfter    = 30 * time.Second // 8.4
	staleRecheck     = time.Second      // re-read the view this often while it is stale
	fetchRetryMin    = time.Second      // least delay before re-fetching a node whose fetch failed
	failureTailLines = 40               // child output lines in a 502
	maxPassesPerStep = 16
)

type instState int

const (
	stStarting instState = iota + 1
	stReady
	stDraining
	stStopping
)

func (s instState) String() string {
	switch s {
	case stStarting:
		return "starting"
	case stReady:
		return "ready"
	case stDraining:
		return "draining"
	case stStopping:
		return "stopping"
	}
	return "absent"
}

// running is the /running column of design 8.1.
func (s instState) running() RunningState {
	switch s {
	case stStarting:
		return RunningStarting
	case stReady, stDraining:
		return RunningReady
	case stStopping:
		return RunningStopping
	}
	return RunningStopped
}

// phase subdivides starting (and records how far a stopping instance got).
type phase int

const (
	phLaunching phase = iota + 1 // Launcher.Start called; result pending
	phLoading                    // child running, waiting for health
	phRunning                    // child healthy (ready or later)
	// phWorkers (agents membership): the worker launches are being started on
	// the agents; no child yet.
	phWorkers
)

func (p phase) String() string {
	switch p {
	case phLaunching:
		return "launching"
	case phLoading:
		return "loading"
	case phRunning:
		return "running"
	case phWorkers:
		return "workers"
	}
	return ""
}

// inst is one instance (design 8.1). At most one per profile.
type inst struct {
	// tight are the nodes of a tight fit (tight.go): the load fits them
	// without its margin only. Empty for any other load.
	tight []PlanMemoryNode
	iid   uint64
	// key is the instance key (trace.go): its queue entry's, so a load that
	// went back to the queue has the same key at its next try. Unique across
	// restarts; carried by its launches, events and requests.
	key       string
	prof      *core.Profile
	state     instState
	phase     phase
	placement core.Placement
	created   time.Time
	// The queue entry this instance was started for, kept so a returned
	// instance (7.5) restores its place and accumulated clock.
	entryCreated time.Time
	entrySeq     uint64
	entryClock   time.Duration

	waiters []*waiter // starting only

	child       instance.Child
	childRan    bool
	argv        []string
	logFile     string // full child output on disk; empty when not kept
	loadTimeout time.Duration
	loadDL      time.Time

	readyAt, lastUsed time.Time
	loadDuration      time.Duration
	inFlight          int
	drainInFlight     int // in_flight when draining began; it may only fall
	victimOf          string
	stopMode          instance.StopMode
	// drain: an operator asked it to stop once its runs finish (drain.go);
	// it admits nothing meanwhile, as a draining victim.
	drain bool

	nextLoadLog time.Time

	// The load attempt (loadreport.go): from child start to ready, failure or cancel.
	sessionID   string
	sessionAt   time.Time
	sessionDone bool
	// Agent worker launches (agents.go); zero in fleet membership.
	workers    bool          // worker launches were requested; they are stopped when the instance goes
	forceNodes []core.NodeID // nodes whose launch is stopped with force (force unload)
	// leaseNodes are the placement's machines with their roles, built at the
	// first admission and shared read-only by every lease (leaseNodesOf).
	leaseNodes []LeaseNode
	// gone is closed when the instance is removed: the leases of its
	// requests end with it (a host on a node that went away leaves no
	// connection to break).
	gone chan struct{}
	// cutBy is set, before the instance is killed on purpose with requests
	// in flight (a forced unload), to the answer those requests get: 503
	// unloaded, saying why. Their leases read it (Lease.CutBy) when the
	// model server's connection breaks. Nil: never cut on purpose.
	cutBy *atomic.Pointer[Error]

	// baseFree is each node's free figure when the instance was created
	// (reserve.go): what the node gives up for it is measured against it.
	baseFree map[core.NodeID]int
	// baseUnsettled: the nodes an instance that ran left within one
	// free_average_window before this one was created; their base may still
	// show it, so no overhead reading is taken there (unsettledBase).
	baseUnsettled map[core.NodeID]bool
	// cyclePeak is the most each node gave up for this instance in this
	// load-to-unload cycle (reserve.go, endPeakCycle).
	cyclePeak map[core.NodeID]int
	// settleUse is what each node gave up for this instance one
	// free_average_window after ready (settleWhy: why a node has none);
	// settleTaken once the reading was made. Collected for the
	// instanceUnloaded event only (peakcycle.go); never read for a decision.
	settleUse   map[core.NodeID]int
	settleWhy   map[core.NodeID]string
	settleTaken bool
	// planned is what the plan reserved on each node of the placement when
	// the instance was created, in placement order; nil when the need was
	// not known. Reported in the instanceUnloaded event beside the cycle's
	// peaks (peakcycle.go); never read for a decision.
	planned []reservedShare
	// anonNow is the anonymous memory of its role's process on the
	// scheduler's machine at the latest reading, anonAt (hostbudget.go).
	anonNow int
	anonAt  time.Time

	// script is what a kind: script instance runs (script.go); nil for any
	// other kind.
	script *scriptInst

	benchRun   string // the bench run whose request started this instance (history records only)
	served     int    // requests admitted (logged when the instance stops)
	stopReason string // why it is being stopped (first reason wins), for the log
	// For the load's step lines (steps.go) only; never read for a decision.
	fault     fault     // what ended it
	over      bool      // its failed or returned step was logged
	sentAt    time.Time // when the serving launch was sent
	stopAt    time.Time // when it began to stop
	victimKey string    // the key of the entry it was last evicted for
	exit      string    // how the child ended, for the event history
	exitWord  string    // the same as its reason word (exitWord), for the log
}

func (in *inst) nodeIDs() []core.NodeID {
	out := make([]core.NodeID, len(in.placement.Nodes))
	for i, n := range in.placement.Nodes {
		out[i] = n.ID
	}
	return out
}

func (in *inst) hasRemote() bool {
	for _, n := range in.placement.Nodes {
		if !n.Local {
			return true
		}
	}
	return false
}

// waiter is one request waiting for an instance: in a queue entry or on a
// starting instance. It is answered exactly once.
type waiter struct {
	id        uint64
	profile   string
	alias     bool
	synthetic bool        // POST /api/load: never disconnects, removed at ready
	reply     chan answer // nil for synthetic waiters
	answered  bool
	benchRun  string // X-Bench-Run id of the benchmark run that sent it; only tags history records
	reqID     int64  // trace.go: the request log's id of the request; 0 for none
	// scriptJudged: a script profile's queue pass has judged this waiter
	// against a script result once; it is no longer an arrival
	// (refusePausedArrivals).
	scriptJudged bool
}

// grant is a successful admission.
type grant struct {
	ID      uint64
	Addr    string
	APIKey  string // the key requests to Addr carry; "" for none
	Profile string
	Alias   bool
	Gone    <-chan struct{} // closed when the instance is removed
	CutBy   func() *Error   // why the instance was stopped on purpose; nil when it was not
	// Where the request runs, for the request log: the instance, its load
	// session and its machines with their roles (shared, never modified).
	Instance    uint64
	InstanceKey string
	Session     string
	ModelFile   string // inst.modelFile
	Nodes       []LeaseNode
	// Family is the API family of a script instance (script.go); "" for
	// other kinds.
	Family string
	// Wire is the script instance's request defaults and usage mapping
	// (wire.go).
	Wire wire
}

type answer struct {
	grant *grant
	err   *Error
}

// entry is a profile's queue entry (design 8.3).
type entry struct {
	// notNowLogged is the state of a script's named node last logged for
	// this entry (scriptnotnow.go): one INFO line per state, with the
	// agent's detail message.
	notNowLogged string
	// longReadyLogged is the plan ready timeout last warned about as over a
	// day (script.go warnLongReady): one WARN per value.
	longReadyLogged int
	prof            *core.Profile
	seq             uint64
	key             string // trace.go: the key of this entry and of every instance started for it
	created         time.Time
	clock           time.Duration // accumulated unclaimed time
	waiters         []*waiter

	claim      []core.NodeID   // nil when unclaimed
	victims    []string        // profiles of victim instances
	stoppedAny bool            // a victim has been stopped (or exited)
	evicted    []string        // profiles stopped for this entry, also under an earlier claim: a script entry evicts each once (evictedFor)
	evictHeld  time.Time       // when evictWaits first held its eviction (neverfits.go)
	occ        *occCase        // its only option was an occupied node (occupied.go)
	held       heldReason      // why plan() evicted nothing for it on its latest pass (evictheld.go); zero when it did, or did not get there
	heldLogged map[string]bool // the heldReason keys already logged for this entry (evictheld.go)
	script     *scriptRun      // script.go: the profile script's run for this entry (kind script)
	// For the entry's step lines (steps.go) only; never read for a decision.
	plannedLogged string    // the script's result last logged
	end           *entryEnd // how it ends, when no load is started for it
	started       bool      // a load is started for it
	dropLogged    bool
	turnAt        time.Time // since when a script entry that could start waits for older ones (script_queueorder.go); else zero
}

func (e *entry) claimed() bool { return e.claim != nil }

type settlePhase int

const (
	setNone settlePhase = iota
	setWaiting
	setFetching
	setFailed
)

func (s settlePhase) String() string {
	switch s {
	case setWaiting:
		return "settling"
	case setFetching:
		return "fetching"
	case setFailed:
		return "fetch-failed"
	}
	return ""
}

// nodeState is the scheduler's bookkeeping for one node.
type nodeState struct {
	holder string // profile holding it
	claim  string // profile of the entry claiming it

	settle   settlePhase
	settleAt time.Time // end of settle wait, or next fetch retry
	fetchGen uint64
	fetched  *core.Node // figures from the post-settle fetch
	fetchKey core.Node  // the view entry when the fetch was done
	fetchHad bool       // whether the view had the node then
	failLog  bool       // the fetch failure of this outage is already logged

	// heldChanged is when what is placed on the node last changed (placed or
	// released): the average free figure is not used for a window after it
	// (reserve.go, avgStale).
	heldChanged time.Time
	// releasedAt is when an instance that ran (the settling kind of
	// release) last left the node: its figure may still show it for a while
	// (neverfits.go, justReleased). A refused or returned placement that
	// never ran does not set it.
	releasedAt time.Time
	// expectStop: the release left worker launches of ours on the node to
	// be stopped, so its memory is back only once the view has seen them
	// end (neverfits.go, justReleased).
	expectStop bool

	emptyClaim int // free when a claim last failed, or more seen free since (raiseEmpty)
	hasClaim   bool

	quarUntil time.Time
	quarLevel int
	quarOpen  bool          // quarantined and the release not yet logged
	quarWhy   setAsideCause // why and since when (zonefacts.go)

	missingSince time.Time

	// agentHold: a launch on the node was refused (paused,
	// reading_devices, model_source_unreachable) or a pass launch there was
	// not confirmed stopped; the node takes no launch and no probe until
	// then (agents.go, lifecycle.go, helperpass.go).
	agentHold time.Time

	// projecting is the helper job that runs on the node (helperpass.go); 0 when none. Such a node is not free.
	projecting uint64
	// helperCool: a probe's helper failed on the node; no helper goes there
	// until then (probehelpers.go). helperCoolWhy says why.
	helperCool    time.Time
	helperCoolWhy string
	// passEnded is when the last helper job on the node ended
	// (helperpass.go): a busy refusal soon after is its launch still stopping.
	passEnded time.Time

	// lastFile is the model file of the last load that became ready on the
	// node; "" when none since the scheduler started. Used for
	// prefer_last_loaded of fleet.place (scriptplace.go).
	lastFile string
}

type backoff struct {
	until time.Time
	level int
	open  bool // backed off and the end not yet logged
}

type lease struct {
	id       uint64
	profile  string
	iid      uint64
	admitted time.Time // drain.go: run lengths for the drain ETA
}

// schedCore is all scheduler state. It is mutated only by handle (step.go),
// on one goroutine, and depends on its collaborators only through
// interfaces. Slow work is emitted as effects for the runner.
type schedCore struct {
	// avgAlways: avgStale is false for the check under way (evictWaits).
	avgAlways bool
	// wantFig: the nodes last given to a FigureWatch view (neverfits.go).
	wantFig map[core.NodeID]time.Time
	cfg     *config.Config
	clock   Clock
	view    fleet.View
	log     *slog.Logger
	// agents: membership is agents (a WorkerLauncher is set): worker launches
	// replace the pre-flight, node loss acts at once, recovery requests are off.
	agents bool
	// agentLossAfter is nodeLossAfter() with agents: 0, at once. Only tests set
	// it, to keep a silent node long enough for its health rules to show.
	agentLossAfter time.Duration

	now, last time.Time
	seq       uint64

	insts        map[string]*inst
	entries      map[string]*entry
	nodes        map[core.NodeID]*nodeState
	backoffs     map[string]*backoff
	waiters      map[uint64]*waiter
	leases       map[uint64]*lease
	runAvg       map[string]time.Duration // drain.go: average run length per profile
	needOps      []needOp                 // store writes, taken by the runner after each step (needs.go)
	persist      bool                     // a need store is attached: learned needs are queued for it
	restoredLast lastFileRows             // each node's last ready model file as stored before this start (lastfile.go)
	steps        uint64                   // events handled (checkGated)
	gated        gateMark                 // the latest gate call (checkGated)
	localMem     localMemReading          // the scheduler machine's MemAvailable (hostbudget.go)

	raw           map[core.NodeID]core.Node // view this step
	kinds         map[core.NodeID]string    // the last device kind each node's view reported
	fresh         bool
	age           time.Duration
	seenReconnect time.Time
	excludedSeen  map[core.NodeID]bool          // excluded nodes already logged
	steady        map[core.NodeID]int           // stable.go: each node's live budget held still
	unplaced      map[core.NodeID]string        // why a listed node takes no new load (NodeGate), read with the view
	unplacedMsg   map[core.NodeID]string        // the message of that reason (NodeGateDetail), when it has one
	scriptGone    map[core.NodeID]time.Time     // remote node or known machine -> when it was first seen absent or offline in a live view (scriptnotnow.go)
	absent        []KnownAbsentNode             // KnownAbsentView, read with the view this step, before its nodes
	scriptLeft    map[core.NodeID]leftNode      // remote nodes that left the view (removed, left) and when (scriptnotnow.go)
	prevRemote    map[core.NodeID]string        // the remote nodes and known machines of the last live view, by name (trackScriptLeft)
	health        map[core.NodeID]*workerHealth // worker health (workerhealth.go)
	probeGen      uint64
	recov         map[core.NodeID]*recoveryNode // recovery requests (recovery.go)
	nonceFn       func() string                 // nonce source; nil: crypto/rand (tests set it)

	shutdown   bool
	shutdownDL time.Time
	stopAll    bool
	killAll    bool
	finished   bool
	stopLogged bool // "shutdown stopping instances" logged
	doneLogged bool // "shutdown complete" logged

	recent  []LoadOutcome // finished load attempts, newest first (loadreport.go)
	effects []effect
	feed    []FeedEvent
	feedSeq uint64

	// History (history.go).
	hist        []history.Event
	memNext     map[core.NodeID]time.Time // next periodic nodeMemory sample per node that backs an instance
	lastRefusal map[string]RefusalStatus  // newest recorded refusal per profile (status only; not deduplicated)
	refused     map[string]*refusal       // last recorded refusal per profile and reason
	viewSeen    bool
	viewFresh   bool
	viewConn    bool
	staleAt     time.Time
	downAt      time.Time
	changed     bool

	// fitting is the instance whose own placement is being checked at exact
	// figures (fitAndLaunch); its reservation does not count against it.
	fitting *inst

	// helpers is what the core keeps about probes with helpers
	// (probehelpers.go).
	helpers helperState
	// scriptPeaks is the most a script instance's node gave up for it after
	// ready, by profile, node kind and build (script.go); this run only.
	scriptPeaks map[string]int
	// keys are the script instances' launch keys for masking text outside
	// the loop (keymask.go); it has its own lock.
	keys *keySet
	// engines is the engine store (ScriptDeps.Engines): a script plan whose
	// role names a build the store no longer lists is refused (checkPlan).
	// nil: not checked.
	engines interface {
		Get(enginestore.Ref) (enginestore.Package, bool)
	}
	// meas is the script measurements (measure.go).
	meas measureState
	// local runs script roles on the scheduler's own machine
	// (Options.Local); nil: none may run there.
	local *LocalLaunch
}

func newCore(cfg *config.Config, clock Clock, view fleet.View, log *slog.Logger) *schedCore {
	if log == nil {
		log = slog.Default()
	}
	c := &schedCore{
		cfg: cfg, clock: clock, view: view, log: log,
		insts: map[string]*inst{}, entries: map[string]*entry{}, nodes: map[core.NodeID]*nodeState{},
		backoffs: map[string]*backoff{}, waiters: map[uint64]*waiter{}, leases: map[uint64]*lease{}, runAvg: map[string]time.Duration{},
		raw: map[core.NodeID]core.Node{}, excludedSeen: map[core.NodeID]bool{}, steady: map[core.NodeID]int{},
		scriptGone: map[core.NodeID]time.Time{}, health: map[core.NodeID]*workerHealth{},
		recov: map[core.NodeID]*recoveryNode{}, scriptPeaks: map[string]int{}, memNext: map[core.NodeID]time.Time{}, refused: map[string]*refusal{}, lastRefusal: map[string]RefusalStatus{},
		keys: newKeySet(),
	}
	return c
}

func (c *schedCore) next() uint64 { c.seq++; return c.seq }

func (c *schedCore) ns(id core.NodeID) *nodeState {
	n := c.nodes[id]
	if n == nil {
		n = &nodeState{}
		c.nodes[id] = n
	}
	return n
}

func (c *schedCore) instByIID(iid uint64) *inst {
	for _, in := range c.insts {
		if in.iid == iid {
			return in
		}
	}
	return nil
}

func (c *schedCore) anyStarting() bool {
	for _, in := range c.insts {
		if in.state == stStarting {
			return true
		}
	}
	return false
}

func (c *schedCore) orderedEntries() []*entry {
	out := make([]*entry, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].created.Equal(out[j].created) {
			return out[i].created.Before(out[j].created)
		}
		return out[i].seq < out[j].seq
	})
	return out
}

func (c *schedCore) sortedInsts() []*inst {
	out := make([]*inst, 0, len(c.insts))
	for _, in := range c.insts {
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].prof.Name < out[j].prof.Name })
	return out
}

func (c *schedCore) sortedNodeIDs() []core.NodeID {
	seen := map[core.NodeID]bool{}
	var ids []core.NodeID
	for id := range c.raw {
		seen[id] = true
		ids = append(ids, id)
	}
	for id := range c.nodes {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for id := range c.health { // a worker tracked as hung after node loss may be gone from the view and from c.nodes
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// ---- node figures and eligibility (design 7.1) ----

// node returns the node's effective figures: the view entry, replaced by
// the post-settle fetch while the view has not changed since.
func (c *schedCore) node(id core.NodeID) (core.Node, bool) {
	if ns := c.nodes[id]; ns != nil && ns.fetched != nil {
		return *ns.fetched, true
	}
	n, ok := c.raw[id]
	return n, ok
}

// liveBudget is the memory the scheduler may use on a free node, the
// headroom kept. With placement_uses_reserved it is the reserved figure
// (reserve.go): the lower of the latest and the average free figure, less
// what is reserved there but not measured yet.
func (c *schedCore) liveBudget(id core.NodeID, n core.Node) int {
	free := n.FreeMiB
	if c.cfg.Defaults.PlacementUsesReserved {
		if n.FreeAvgKnown && !c.avgStale(id) {
			free = min(free, n.FreeAvgMiB)
		}
		free -= c.unmeasuredReserve(id)
	}
	return free - n.HeadroomMiB
}

// emptyMiB is the best known figure for the node with nothing of ours on
// it: min(total, free when a claim last failed or more seen free since).
func (c *schedCore) emptyMiB(id core.NodeID, n core.Node) int {
	e := n.TotalMiB
	if ns := c.nodes[id]; ns != nil {
		if ns.hasClaim && ns.emptyClaim < e {
			e = ns.emptyClaim
		}
	}
	return e
}

// raiseEmpty replaces the figure a failed claim left on a node by the node's
// free figure once that is higher: what the node shows free it has, so no
// profile that fits it is refused for the old figure. Not while the node
// settles or something of ours just left it: its figure is not settled then.
func (c *schedCore) raiseEmpty() {
	for id, ns := range c.nodes {
		if !ns.hasClaim || ns.settle != setNone || c.justReleased(id) {
			continue
		}
		if n, ok := c.node(id); ok && !n.FreeUnknown {
			ns.emptyClaim = max(ns.emptyClaim, n.FreeMiB)
		}
	}
}

func (c *schedCore) planBudget(id core.NodeID, n core.Node) int {
	return c.emptyMiB(id, n) - n.HeadroomMiB
}

// excluded: exclude_nodes keeps the node out of the pool (design 6). An
// excluded node is not reachable, so it is never eligible, never counted in
// capacity checks or plans.
func (c *schedCore) excluded(n core.Node) bool { return c.cfg.Excluded(n.ID, n.Hostname) }

// noAuto: no_auto_nodes keeps automatic placement off the node (CR-9 review).
// It stays eligible; only a script that names it uses it.
func (c *schedCore) noAuto(n core.Node) bool { return c.cfg.NoAuto(n.ID, n.Hostname) }

// autoOff: profile p is placed automatically and n is in no_auto_nodes, so
// p may neither be placed on n nor evict what runs there.
// A command profile is never automatic: it runs on the local node alone by
// definition, so no_auto_nodes does not apply to it (exclude_nodes does).
func (c *schedCore) autoOff(p *core.Profile, n core.Node) bool {
	return !localOnly(p) && c.noAuto(n)
}

// reachable: the local node, or online in a fresh view with an address.
func (c *schedCore) reachable(n core.Node) bool {
	if c.excluded(n) || c.unplaced[n.ID] == UnplacedNoTierMatch || c.unplaced[n.ID] == UnplacedBadFloor {
		return false // agents.go: a node without a tier is outside the pool
	}
	if n.Local {
		return true
	}
	return c.fresh && n.Online && n.Addr != ""
}

func (c *schedCore) quarantined(id core.NodeID) bool {
	ns := c.nodes[id]
	return ns != nil && c.now.Before(ns.quarUntil)
}

// eligible is design 7.1's eligibility without the two profile-specific
// rules (allow_tiers, budget ≥ min_share) that the placer applies. A node
// whose post-settle fetch failed is treated as offline.
func (c *schedCore) eligible(id core.NodeID) bool {
	n, ok := c.node(id)
	if !ok || !c.reachable(n) || c.quarantined(id) {
		return false
	}
	if ns := c.nodes[id]; ns != nil && ns.settle == setFailed {
		return false
	}
	return true
}

// isFree: eligible, not held, not claimed, not settling.
func (c *schedCore) isFree(id core.NodeID) bool {
	if !c.eligible(id) {
		return false
	}
	if c.noNewLoad(id) {
		return false
	}
	ns := c.nodes[id]
	return ns == nil || (ns.holder == "" && ns.claim == "" && ns.settle == setNone && ns.projecting == 0)
}

// noNewLoad: a paused, held or unplaced node takes no new load (agents.go). A
// load already on it continues, but it is neither placed on nor evicted for.
func (c *schedCore) noNewLoad(id core.NodeID) bool {
	n, _ := c.node(id)
	return n.Paused || c.agentHeld(id) || c.unplaced[id] != "" || c.passSettling(id)
}

// localOnly restricts kind: command profiles to the local node.
func localOnly(p *core.Profile) bool { return p.Kind == core.KindCommand }

// candidate is node id as the placer sees it at budget. steady: the budget
// is a live one, ordered by the figure held still (stable.go).
func (c *schedCore) candidate(id core.NodeID, n core.Node, budget int, steady bool) placer.Candidate {
	cd := placer.FromNode(n, budget)
	cd.Name = n.Hostname
	if steady {
		cd.SteadyMiB = c.steadyOf(id, budget)
	}
	return cd
}

// freeCandidates are the free nodes at live budgets, for Place. named: as
// for evictables.
func (c *schedCore) freeCandidates(p *core.Profile, named bool) []placer.Candidate {
	var out []placer.Candidate
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || !c.isFree(id) || (localOnly(p) && !n.Local) || (!named && c.autoOff(p, n)) {
			continue
		}
		out = append(out, c.candidate(id, n, c.liveBudget(id, n), true))
	}
	return out
}

// request is the placer request of a command profile: one node (its local
// one) that holds needs_mib, and the margin when it counts.
func (c *schedCore) request(p *core.Profile) placer.Request {
	d := c.cfg.Defaults
	req := placer.Request{NeedMiB: p.NeedsMiB, MaxPool: 1, MinShareMiB: d.MinShareMiB, EqualMiB: d.PlacementToleranceMiB}
	if c.marginCounts() {
		req.MarginMiB = d.MarginMeasuredMiB
	}
	return req
}

// need is the profile's memory need: a command's needs_mib, a script's plan.
func (c *schedCore) need(p *core.Profile) NeedInfo {
	if isScript(p) {
		return c.scriptNeedInfo(p)
	}
	return NeedInfo{MiB: p.NeedsMiB, Source: NeedConfigured}
}

func (c *schedCore) backoffActive(p string) (*backoff, bool) {
	b := c.backoffs[p]
	if b == nil || !c.now.Before(b.until) {
		return b, false
	}
	return b, true
}

// hold is clamp(load_duration, min_hold, max_hold) (design 8.3).
func (c *schedCore) hold(in *inst) time.Duration {
	h := in.loadDuration
	if h < c.cfg.Defaults.MinHold {
		h = c.cfg.Defaults.MinHold
	}
	if h > c.cfg.Defaults.MaxHold {
		h = c.cfg.Defaults.MaxHold
	}
	return h
}

func (c *schedCore) emit(k FeedKind, profile string, f func(*FeedEvent)) {
	c.feedSeq++
	ev := FeedEvent{Seq: c.feedSeq, Kind: k, Time: c.now, Profile: profile}
	if f != nil {
		f(&ev)
	}
	c.feed = append(c.feed, ev)
}

func (c *schedCore) emitState(in *inst, s RunningState) {
	c.emit(FeedInstance, in.prof.Name, func(e *FeedEvent) {
		e.State = s
		if s == RunningReady {
			e.ReadySince = in.readyAt
		}
	})
}

// markCut records the answer for in's requests in flight before in is
// killed on purpose; the first reason given stays.
func (in *inst) markCut(e *Error) {
	if in.cutBy != nil {
		in.cutBy.CompareAndSwap(nil, e)
	}
}

// cutReader is what a lease reads: the answer markCut recorded, or nil.
func (in *inst) cutReader() func() *Error {
	p := in.cutBy
	return func() *Error {
		if p == nil {
			return nil
		}
		return p.Load()
	}
}
