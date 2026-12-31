package scheduler

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Asynchronous probes and probes with helper roles (docs/script-profiles.md
// "Probes with helpers"; design llama-r6-design.md). Nothing here knows an
// engine: a helper is a program of an engine set that a profile script names
// with role(...), started on a node for the probe only, and the tool is a
// package tool run in the probe sandbox on this machine.
//
// A probe with helpers runs as a background job, never inside a script run:
//
//	script run (off the loop) -> runHost.ProbeAsync: cached answer, or pending
//	                          -> evHelperWanted (only from a request's run)
//	core: helperAdmit         -> refused: effHelperHeld (pending with the reason)
//	                          -> admitted: every helper node marked as the job's
//	                             (a projection pass of its own, c.proj.passes:
//	                             not free, no load, claim or other pass there),
//	                             effHelperRun
//	job (off the loop)        -> the helpers' generic launches (no expect, no
//	                             files), the tool against their addresses, the
//	                             launches stopped and waited for; the answer is
//	                             cached; evHelperProbed
//	core: helperProbed        -> the nodes are released as after a pass, a node
//	                             whose helper failed gets helperCooldown, the
//	                             waiting script entries run again.
//
// Rules (tested in probehelpers_test.go):
//   - a helper runs only on a node that is free now (isFree: eligible, not
//     paused, not held, claimed, settling or in another pass), not local, whose
//     agent takes generic launches, not in a helper cooldown, and that no
//     other waiting request may use: no other script entry's current plan
//     names it, and no built-in entry forces it or may be placed there. A busy node is never used: a
//     probe never evicts or disturbs a load;
//   - a plan (POST /api/plan, any read) never starts helpers: it answers from
//     the cache, or pending;
//   - one helper job at a time; at most helperStartsMax starts per
//     helperStartsWindow over the fleet and helperScopeMax per asking profile
//     and script text;
//   - the tool runs in the probe sandbox, one at a time, as every probe.

const (
	helperStartsWindow = 10 * time.Minute
	helperStartsMax    = 6
	helperScopeMax     = 2
	// helperCooldown: no helper goes to a node whose helper failed for this
	// long (the key is not marked failed: the node was the cause). A helper
	// that exits at start fails the key instead (its args are the script's).
	helperCooldown = 10 * time.Minute
	// helperHoldFor is how long a probe whose tool did not run is not tried
	// again (the script's replan period).
	helperHoldFor = scriptReplan
	// helperHoldMax bounds the hold of a probe with helpers, which doubles
	// with each job in a row whose tool did not run: at the default
	// queue_timeout (600 s) a waiting request makes at most 8 such jobs, and
	// still gets tries late in its wait.
	helperHoldMax = 32 * helperHoldFor
	// helperRefusedFor is how long a refused job's reason is answered before
	// a run asks again: longer than the replan period, so the next run still
	// finds it, and the one after asks.
	helperRefusedFor = scriptReplan * 3 / 2
	// heldKeep is how long after its hold a reason is still shown beside
	// "starting its helpers" when a run asks again.
	heldKeep = time.Minute
	// helperLoggedMax bounds the refusals remembered as logged.
	helperLoggedMax = 512
	// asyncNotRun is the pending reason of a background probe whose tool did
	// not run (no probe slot, the sandbox refused it, no temporary folder):
	// no failure is kept, so without a hold each answer would run the script,
	// and the probe, again at once.
	asyncNotRun = "the tool did not run (no probe slot, or this machine refused it; the scheduler's log has the reason); it is tried again"
	// asyncCacheMax bounds the cached answers (least recently used goes).
	asyncCacheMax = 512
)

// helperSlotWait is how long a helper job's tool waits for the probe slot,
// apart from the tool's own limit (ProbeTimeout): the helpers are already
// up, and a slot taken by another probe is no failure of this one.
var helperSlotWait = helperSlotMax

// helperJobBound is the longest a helper job keeps its nodes beyond
// worker_start_timeout (helperJobMax adds it), from its parts.
const (
	helperStartGrace = 5 * time.Second  // on top of worker_start_timeout
	helperSlotMax    = 2 * time.Minute  // the tool's wait for the probe slot
	helperToolMax    = 30 * time.Second // the tool (ProbeTimeout's default)
	helperStopMax    = 15 * time.Second // the helpers' end (pool stopExitWait)

	helperJobBound = helperStartGrace + helperSlotMax + helperToolMax + helperStopMax + passStopHold
)

type (
	evHelperWanted struct {
		key, scope, profile string
		req                 script.ProbeRequest
		nodes               []core.NodeID // helper i runs on nodes[i]
	}
	effHelperHeld struct {
		key, why string
	}
	effHelperRun struct {
		job     uint64
		key     string
		scope   string
		req     script.ProbeRequest
		spec    WorkerLaunchSpec
		profile string
	}
	evHelperProbed struct {
		job         uint64
		err         error
		failedNodes []core.NodeID // nodes whose helper failed (refused, not ready, gone)
		unstopped   []core.NodeID
		stopUnknown bool
		stopFrom    time.Time
		peakKiB     int64 // the tool's measured peak (probe_peak.go); 0: not measured
		// step is which step failed, from a fixed vocabulary (helperStep*);
		// exit the tool's exit code (-1: none). Only these reach the history
		// record and the node's cooldown reason; err goes to the log.
		step string
		exit int
		// reading is the node whose agent refused a helper reading_devices
		// (contract 6.2): not its failure, the job is tried again.
		reading core.NodeID
	}
)

func (evHelperWanted) isEvent() {}
func (effHelperHeld) isEffect() {}
func (effHelperRun) isEffect()  {}
func (evHelperProbed) isEvent() {}
func (evAsyncProbed) isEvent()  {}

// evAsyncProbed: an asynchronous probe without helpers has its answer; the
// waiting script entries run again.
type evAsyncProbed struct{}

// helperState is what the core keeps about helper jobs.
type helperState struct {
	starts []helperStart // within helperStartsWindow
	// logged are the refusals in the log already, by key and reason: a
	// waiting script asks again every few seconds. A key's go when its job
	// starts.
	logged map[helperRefusal]bool
}

type helperRefusal struct{ key, why string }

type helperStart struct {
	at    time.Time
	scope string
	job   uint64
}

// asyncProbes is the off-loop part: cached answers, running keys and held
// reasons. Safe for concurrent use.
type asyncProbes struct {
	mu      sync.Mutex
	done    map[string][]byte
	order   []string // least recently used first
	running map[string]bool
	held    map[string]heldWhy
	notRun  map[string]notRunRow
	blocked map[string]string // key: why its tool could not run at the last look (blockedNow)
}

// notRunRow is the last hold of a key whose jobs' tool did not run.
type notRunRow struct {
	hold time.Duration
	at   time.Time
}

type heldWhy struct {
	why   string
	until time.Time
}

func newAsyncProbes() *asyncProbes {
	return &asyncProbes{done: map[string][]byte{}, running: map[string]bool{}, held: map[string]heldWhy{}, notRun: map[string]notRunRow{}, blocked: map[string]string{}}
}

func (a *asyncProbes) get(key string) ([]byte, bool) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	out, ok := a.done[key]
	if ok {
		a.touch(key)
	}
	return slices.Clone(out), ok
}

// peek is get that leaves the order in which kept answers go as it is.
func (a *asyncProbes) peek(key string) ([]byte, bool) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	out, ok := a.done[key]
	return slices.Clone(out), ok
}

func (a *asyncProbes) touch(key string) {
	if i := slices.Index(a.order, key); i >= 0 {
		a.order = slices.Delete(a.order, i, i+1)
	}
	a.order = append(a.order, key)
}

func (a *asyncProbes) put(key string, out []byte) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	a.done[key] = slices.Clone(out)
	a.touch(key)
	for len(a.order) > asyncCacheMax {
		delete(a.done, a.order[0])
		a.order = a.order[1:]
	}
}

// begin marks key running; false when it was already.
func (a *asyncProbes) begin(key string) bool {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	if a.running[key] {
		return false
	}
	a.running[key] = true
	return true
}

func (a *asyncProbes) end(key string) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	delete(a.running, key)
}

func (a *asyncProbes) isRunning(key string) bool {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	return a.running[key]
}

func (a *asyncProbes) hold(key, why string, until time.Time) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	delete(a.running, key)
	a.held[key] = heldWhy{why: why, until: until}
	for k, h := range a.held {
		if !until.Before(h.until.Add(heldKeep)) {
			delete(a.held, k)
		}
	}
	a.held[key] = heldWhy{why: why, until: until}
}

func (a *asyncProbes) heldReason(key string, now time.Time) string {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	h, ok := a.held[key]
	if !ok || !now.Before(h.until) {
		return ""
	}
	return h.why
}

// lastReason is the reason key was held for, also for heldKeep after the
// hold; "" when there is none.
func (a *asyncProbes) lastReason(key string, now time.Time) string {
	return a.heldReason(key, now.Add(-heldKeep))
}

// notRunHold is how long key is held now that its job's tool did not run
// (again): twice the last hold, up to helperHoldMax. One that is
// helperStartsWindow old is forgotten.
func (a *asyncProbes) notRunHold(key string, now time.Time) time.Duration {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	maps.DeleteFunc(a.notRun, func(_ string, r notRunRow) bool { return now.Sub(r.at) >= helperStartsWindow })
	hold := min(max(2*a.notRun[key].hold, helperHoldFor), helperHoldMax)
	a.notRun[key] = notRunRow{hold: hold, at: now}
	return hold
}

// toolRan ends the doubling of key's hold.
func (a *asyncProbes) toolRan(key string) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	delete(a.notRun, key)
}

// blockedAnew keeps why key's tool could not run ("": it could) and says
// whether that is another answer than at the last look.
func (a *asyncProbes) blockedAnew(key, why string) bool {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	if a.blocked[key] == why {
		return false
	}
	delete(a.blocked, key)
	if why != "" {
		if len(a.blocked) >= helperLoggedMax {
			clear(a.blocked)
		}
		a.blocked[key] = why
	}
	return true
}

// started drops key's held reason: its job runs.
func (a *asyncProbes) started(key string) {
	a.mu.Lock()
	defer supervise.Unlocked("scheduler", a.mu.Unlock)
	delete(a.held, key)
}

// keyDoc is everything that changes a probe's answer; the key is its hash.
// Nodes are named by their facts, not their ids: helpers on nodes of the same
// facts give the same answer. A script that wants a per-node answer puts the
// node in args.
type keyDoc struct {
	Engine    string      `json:"engine"`
	Build     string      `json:"build"`
	Tool      string      `json:"tool"`
	ToolSHA   string      `json:"tool_sha256"`
	Args      []string    `json:"args"` // {file:<rel>} as rel, size and mtime
	MemoryMiB int64       `json:"memory_mib,omitempty"`
	Helpers   []helperDoc `json:"helpers,omitempty"`
}

type helperDoc struct {
	Name       string `json:"name"`
	Runtime    string `json:"runtime"`
	Program    string `json:"program,omitempty"`
	ProgramSHA string `json:"program_sha256,omitempty"`
	// SetSHA is the hash of every file the helper's build lists for the
	// node's platform: a library beside the program changes the answer too
	SetSHA string            `json:"set_sha256,omitempty"`
	Image  string            `json:"image,omitempty"`
	Args   []string          `json:"args"`
	Env    map[string]string `json:"env"`
	Health string            `json:"health,omitempty"`
	Facts  factsDoc          `json:"facts"`
}

// factsDoc is a node's facts that a tool's answer may depend on: not its
// free figures, its name or id.
type factsDoc struct {
	Platform     string          `json:"platform"`
	TotalMiB     int64           `json:"total_device_mib"`
	SharedMemory bool            `json:"shared_memory"`
	Devices      []script.Device `json:"devices"`
}

func factsOf(f script.NodeFacts) factsDoc {
	d := factsDoc{Platform: f.Platform, TotalMiB: f.TotalDeviceMiB, SharedMemory: f.SharedMemory}
	for _, dv := range f.Devices {
		d.Devices = append(d.Devices, script.Device{Kind: dv.Kind, Name: dv.Name, TotalMiB: dv.TotalMiB})
	}
	return d
}

// asyncKey is req's cache key, with the helpers' nodes in order; an error
// says why the probe cannot run at all.
func (h *probeHost) asyncKey(req script.ProbeRequest, facts map[string]script.NodeFacts) (string, []core.NodeID, error) {
	if h.deps.Engines == nil {
		return "", nil, errors.New("no engine store is configured")
	}
	ref := enginestore.Ref{Engine: req.Engine, Build: req.Build}
	pkg, ok := h.deps.Engines.Get(ref)
	if !ok {
		return "", nil, fmt.Errorf("engine build %s/%s is not in the store", req.Engine, req.Build)
	}
	plat := h.deps.ToolsPlatform
	if plat == "" {
		plat = DefaultToolsPlatform()
	}
	listed, ok := listedTool(pkg.Tools[plat], req.Tool)
	if !ok {
		return "", nil, fmt.Errorf("tool %s is not listed by %s/%s for platform %s", req.Tool, req.Engine, req.Build, plat)
	}
	doc := keyDoc{Engine: req.Engine, Build: req.Build, Tool: req.Tool, ToolSHA: listed.SHA256, MemoryMiB: req.MemoryMiB}
	for _, a := range req.Args {
		doc.Args = append(doc.Args, fileToken.ReplaceAllStringFunc(a, func(tok string) string {
			return "{file:" + h.fileStamp(fileToken.FindStringSubmatch(tok)[1]) + "}"
		}))
	}
	var nodes []core.NodeID
	for _, r := range req.Helpers {
		f, ok := facts[r.Node]
		if !ok {
			return "", nil, &pendingErr{fmt.Sprintf("node %s of helper %s takes no new load now (paused, excluded, settling or not reporting)", r.Node, r.Name)}
		}
		hd := helperDoc{Name: r.Name, Runtime: r.Runtime, Program: r.Program, Image: r.Image, Args: r.Args, Env: r.Env, Health: r.Health, Facts: factsOf(f)}
		// a helper may be of another build than the tool (role() takes any
		// imported build): its program is looked up in its own build only
		pkgH := pkg
		if r.Engine != req.Engine || r.Build != req.Build {
			if pkgH, ok = h.deps.Engines.Get(enginestore.Ref{Engine: r.Engine, Build: r.Build}); !ok {
				return "", nil, fmt.Errorf("helper %s: engine build %s/%s is not in the store", r.Name, r.Engine, r.Build)
			}
		}
		if r.Program != "" {
			pf, ok := listedTool(pkgH.Platforms[f.Platform], r.Program)
			if !ok {
				return "", nil, fmt.Errorf("helper %s: %s/%s has no program %s for platform %s", r.Name, r.Engine, r.Build, r.Program, f.Platform)
			}
			hd.ProgramSHA = pf.SHA256
		}
		hd.SetSHA = setSHA(pkgH.Platforms[f.Platform])
		doc.Helpers = append(doc.Helpers, hd)
		nodes = append(nodes, core.NodeID(r.Node))
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nodes, nil
}

// setSHA hashes a build's file list for one platform (path, sha256, size,
// sorted by path).
func setSHA(files []enginestore.File) string {
	fs := slices.Clone(files)
	slices.SortFunc(fs, func(a, b enginestore.File) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.New()
	for _, f := range fs {
		fmt.Fprintf(h, "%s\x00%s\x00%d\n", f.Path, f.SHA256, f.Size)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// shardName matches a split model's shard: <base>-00001-of-00003.gguf.
var shardName = regexp.MustCompile(`^(.*)-(\d{5})-of-(\d{5})(\.gguf)$`)

// fileStamp is rel with its size and modification time, and for a shard of
// a split model those of every shard of the set: a file replaced under the
// same name, or another shard replaced, makes a new key.
func (h *probeHost) fileStamp(rel string) string {
	stamp := func(r string) string {
		if h.deps.FilePath != nil {
			if p, ok := h.deps.FilePath(r); ok {
				if st, err := os.Stat(p); err == nil {
					return fmt.Sprintf("%s@%d@%d", r, st.Size(), st.ModTime().UnixNano())
				}
			}
		}
		return r
	}
	m := shardName.FindStringSubmatch(rel)
	n := 0
	if m != nil {
		n, _ = strconv.Atoi(m[3])
	}
	if n < 1 || n > 512 {
		return stamp(rel)
	}
	parts := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		parts = append(parts, stamp(fmt.Sprintf("%s-%05d-of-%s%s", m[1], i, m[3], m[4])))
	}
	return rel + "#" + strings.Join(parts, "+")
}

// pendingErr is a reason to answer pending, not to fail: it may pass.
type pendingErr struct{ why string }

func (e *pendingErr) Error() string { return e.why }

// ProbeAsync implements script.AsyncProber for one run.
func (h runHost) ProbeAsync(ctx context.Context, req script.ProbeRequest) ([]byte, string, error) {
	if h.s == nil {
		return nil, "", errors.New("this scheduler runs no probes with helpers, wait or memory_mib")
	}
	return h.s.probeAsync(ctx, req, h)
}

func (s *Scheduler) probeAsync(ctx context.Context, req script.ProbeRequest, h runHost) ([]byte, string, error) {
	ph := s.probes
	facts := map[string]script.NodeFacts{}
	for _, f := range h.nodes {
		facts[f.ID] = f
	}
	key, nodes, err := ph.asyncKey(req, facts)
	var pe *pendingErr
	switch {
	case errors.As(err, &pe):
		if req.Wait {
			return nil, "", err
		}
		return nil, pe.why, nil
	case err != nil:
		return nil, "", err
	}
	if out, ok := s.async.get(key); ok {
		return out, "", nil
	}
	// the bound per script and the failure backoff are per profile and
	// script text: profiles sharing one script do not share them (S3)
	scope := h.profile + "/" + probeScope(ctx)
	fkey := failureKey(scope, req.Engine, req.Build, req.Tool, "async", []string{key})
	if err := ph.recentFailure(fkey); err != nil {
		return nil, "", err
	}
	// what can be known here is checked before any helper starts or any
	// background run is made (review M2): the script gets the error now
	prep, err := ph.preflight(ctx, req.Engine, req.Build, req.Tool, req.Args, req.MemoryMiB)
	if err != nil {
		return nil, "", err
	}
	if len(req.Helpers) == 0 {
		if req.Wait {
			out, err := ph.probeWith(ctx, req.Engine, req.Build, req.Tool, req.Args, req.MemoryMiB)
			if err != nil {
				return nil, "", err
			}
			s.async.put(key, out)
			return out, "", nil
		}
		if why := s.async.heldReason(key, s.opts.Clock.Now()); why != "" {
			return nil, why, nil
		}
		if !s.async.begin(key) {
			return nil, "it runs now", nil
		}
		s.goBg("scheduler.probe_async", func(bctx context.Context) {
			defer s.async.end(key)
			out, ran, err := ph.probeRun(withScopeOf(bctx, scope), req.Engine, req.Build, req.Tool, req.Args, req.MemoryMiB, 0)
			switch {
			case err == nil:
				s.async.put(key, out)
			case ran: // only a tool that ran keeps its failure; a slot wait is tried again
				ph.noteFailure(fkey, err)
			default: // not its failure, but no hot loop either
				s.async.hold(key, asyncNotRun, s.opts.Clock.Now().Add(helperHoldFor))
				if s.opts.Logger != nil {
					s.opts.Logger.Warn("background probe did not run; tried again", "profile", h.profile, "tool", req.Tool, "engine", req.Engine, "build", req.Build, "err", err)
				}
			}
			s.post(context.Background(), evAsyncProbed{})
		}, func(p any) {
			s.async.end(key)
			ph.noteFailure(fkey, internalErr(p))
		})
		return nil, "it runs now (started)", nil
	}
	if s.async.isRunning(key) {
		return nil, "its helpers run now", nil
	}
	if why := s.async.heldReason(key, s.opts.Clock.Now()); why != "" {
		return nil, why, nil
	}
	if !h.mayStart {
		return nil, "a request for the profile starts its helpers first; a plan never starts them", nil
	}
	// no helper starts for a tool that could not run now: the request waits,
	// and its next run (scriptReplan) looks again
	why, detail, err := ph.blockedNow(ctx, prep)
	if err != nil {
		return nil, "", fmt.Errorf("tool %s: %v", req.Tool, err)
	}
	if s.async.blockedAnew(key, why) && detail != nil && s.opts.Logger != nil {
		s.opts.Logger.Warn("probe with helpers not started: the tool cannot run now", "profile", h.profile, "tool", req.Tool, "engine", req.Engine, "build", req.Build,
			"key", shortBuild(key), "reason", why, "err", detail)
	}
	if why != "" {
		return nil, "its helpers are not started: " + why, nil
	}
	if !s.async.begin(key) {
		return nil, "its helpers run now", nil
	}
	if !s.post(ctx, evHelperWanted{key: key, scope: scope, profile: h.profile, req: req, nodes: nodes}) {
		s.async.end(key)
		return nil, "", errShutting()
	}
	if why := s.async.lastReason(key, s.opts.Clock.Now()); why != "" {
		return nil, "starting its helpers (not started before: " + why + ")", nil
	}
	return nil, "starting its helpers", nil
}

// helperJobMax is the longest a helper job keeps its nodes: a request that
// waits for one of them is delayed by at most this.
func (c *schedCore) helperJobMax() time.Duration {
	return max(c.cfg.Defaults.WorkerStartTimeout, time.Second) + helperJobBound
}

// waitsWithoutNode: the entry's last script run ended in fleet.wait
// (scriptwait.go), so there is no plan that says which nodes it waits for.
func waitsWithoutNode(e *entry) bool {
	if e.script == nil {
		return false
	}
	_, ok := scriptWaits(e.script.err)
	return ok
}

// waitsFor is a waiting request's profile that may use node n though no plan
// names it ("" when none): one of a built-in kind that forces it, or, with no
// forced nodes, any whose tiers and the no_auto rule allow it. Its nodes are
// decided at each pass, so unlike a script's plan no list of them is kept. A
// script that waits in fleet.wait counts as such a profile without
// forced nodes; asker, whose probe it is, does not keep itself off.
func (c *schedCore) waitsFor(n core.Node, asker string) string {
	for _, name := range slices.Sorted(maps.Keys(c.entries)) {
		e := c.entries[name]
		p := e.prof
		if localOnly(p) || len(e.waiters) == 0 || c.insts[name] != nil || isScript(p) && (name == asker || !waitsWithoutNode(e)) {
			continue
		}
		if len(p.ForceNodes) > 0 {
			for _, f := range p.ForceNodes {
				if id, err := c.view.Resolve(f); err == nil && id == n.ID {
					return name
				}
			}
			continue
		}
		if !c.autoOff(p, n) && (len(p.AllowTiers) == 0 || slices.Contains(p.AllowTiers, n.Priority)) {
			return name
		}
	}
	return ""
}

// helperAdmit says why the helper job for ev cannot start now, or "".
func (c *schedCore) helperAdmit(ev evHelperWanted) string {
	if !c.agents {
		return "helpers need agents membership"
	}
	if q := c.cfg.Defaults.QueueTimeout; q <= c.helperJobMax() {
		return fmt.Sprintf("a probe's helpers may keep a node for %v, and queue_timeout is %v: a request that waits for the node could run out of it", c.helperJobMax(), q)
	}
	for _, ps := range c.proj.passes {
		if ps.helper {
			return "another probe's helpers run now (one at a time)"
		}
	}
	c.helpers.starts = slices.DeleteFunc(c.helpers.starts, func(s helperStart) bool { return c.now.Sub(s.at) >= helperStartsWindow })
	if len(c.helpers.starts) >= helperStartsMax {
		return fmt.Sprintf("at most %d probes with helpers start per %v over the fleet", helperStartsMax, helperStartsWindow)
	}
	mine := 0
	for _, s := range c.helpers.starts {
		if s.scope == ev.scope {
			mine++
		}
	}
	if mine >= helperScopeMax {
		return fmt.Sprintf("at most %d probes with helpers start per %v for one script", helperScopeMax, helperStartsWindow)
	}
	ef, _ := c.view.(EngineFactsView)
	for i, id := range ev.nodes {
		name := ev.req.Helpers[i].Name
		n, ok := c.node(id)
		switch {
		case !ok:
			return fmt.Sprintf("helper %s: node %s is not known", name, id)
		case n.Local:
			return fmt.Sprintf("helper %s: node %s is the scheduler's own machine", name, c.nodeName(id))
		case !c.isFree(id):
			return fmt.Sprintf("helper %s: node %s is not free (%s); a probe never evicts or waits beside a load", name, c.nodeName(id), c.notFreeWhy(id))
		}
		if ns := c.nodes[id]; ns != nil {
			if ns.probing != 0 {
				return fmt.Sprintf("helper %s: node %s runs a projection probe", name, c.nodeName(id))
			}
			if c.now.Before(ns.helperCool) {
				return fmt.Sprintf("helper %s: node %s had a helper fail (%s); none goes there until %s", name, c.nodeName(id), ns.helperCoolWhy, ns.helperCool.UTC().Format(time.RFC3339))
			}
		}
		if ef == nil {
			return "no node reports agent facts"
		}
		f, ok := ef.EngineFacts(id)
		if !ok || !slices.Contains(f.Capabilities, agentproto.CapGenericLaunch) {
			return fmt.Sprintf("helper %s: node %s does not take generic launches", name, c.nodeName(id))
		}
		// the helper memory rule: a helper states no needs, so on a node
		// whose device memory is its system memory it goes only where the
		// free figures leave room above the watchdog floor
		if n.SharedMemory {
			if dev, _ := c.scriptRoom(id, n, f, roomNow); dev <= 0 {
				return fmt.Sprintf("helper %s: node %s has no free memory above its watchdog floor", name, c.nodeName(id))
			}
		}
		if pname := c.waitsFor(n, ev.profile); pname != "" {
			return fmt.Sprintf("helper %s: node %s may be used by %s, which waits", name, c.nodeName(id), pname)
		}
		for _, pname := range slices.Sorted(maps.Keys(c.entries)) {
			e := c.entries[pname]
			// a pending plan is never launched (checkPlan): it keeps no node
			// from another probe's helpers, or two pending profiles would
			// block each other until queue_timeout (review S4)
			if pname == ev.profile || e.script == nil || e.script.plan == nil || len(e.script.plan.Pending) > 0 {
				continue
			}
			for _, r := range e.script.plan.Roles {
				if r.Node == string(id) {
					return fmt.Sprintf("helper %s: node %s is planned for %s, which waits", name, c.nodeName(id), pname)
				}
			}
		}
	}
	return ""
}

// logRefusal logs why a helper job was not started, once per key and reason.
func (c *schedCore) logRefusal(ev evHelperWanted, why string) {
	r := helperRefusal{ev.key, why}
	if c.helpers.logged[r] {
		return
	}
	if c.helpers.logged == nil || len(c.helpers.logged) >= helperLoggedMax {
		c.helpers.logged = map[helperRefusal]bool{}
	}
	c.helpers.logged[r] = true
	c.log.Info("probe with helpers not started", "profile", ev.profile, "tool", ev.req.Tool, "engine", ev.req.Engine, "build", ev.req.Build,
		"nodes", c.nodeNames(ev.nodes), "key", shortBuild(ev.key), "reason", why)
}

// helperWanted takes a request for a helper job.
func (c *schedCore) helperWanted(ev evHelperWanted) {
	if why := c.helperAdmit(ev); why != "" {
		c.logRefusal(ev, why)
		c.effects = append(c.effects, effHelperHeld{key: ev.key, why: why})
		return
	}
	maps.DeleteFunc(c.helpers.logged, func(r helperRefusal, _ bool) bool { return r.key == ev.key })
	job := c.next()
	ps := &projPass{job: job, profile: ev.profile, nodes: slices.Clone(ev.nodes), started: c.now, helper: true}
	if c.proj.passes == nil {
		c.proj.passes = map[uint64]*projPass{}
	}
	c.proj.passes[job] = ps
	c.helpers.starts = append(c.helpers.starts, helperStart{at: c.now, scope: ev.scope, job: job})
	spec := WorkerLaunchSpec{IID: job, Profile: ev.profile, Label: "probe helpers: " + ev.req.Engine + " " + ev.req.Tool}
	var helpers []map[string]any
	for i, id := range ev.nodes {
		c.ns(id).projecting = job
		r := ev.req.Helpers[i]
		n, _ := c.node(id)
		g := agentproto.GenericSpec{Engine: r.Engine, Build: r.Build, Runtime: r.Runtime, Program: r.Program, Image: r.Image,
			Args: slices.Clone(r.Args), Env: cloneEnv(r.Env), HealthPath: r.Health, APIKey: newAPIKey(), Files: []string{}}
		c.keys.put(job, r.Name, g.APIKey)
		// no expect figures: the agent makes no fit check, and nothing is loaded
		spec.Workers = append(spec.Workers, WorkerTarget{Node: id, MinMemAvailableMiB: c.floorOf(n), Generic: &g, Role: r.Name})
		helpers = append(helpers, map[string]any{"name": r.Name, "node": c.nodeName(id), "program": scriptProgram(r)})
	}
	c.changed = true
	names := c.nodeNames(ev.nodes)
	c.log.Info("probe with helpers started", "profile", ev.profile, "tool", ev.req.Tool, "engine", ev.req.Engine, "build", ev.req.Build, "nodes", names, "key", shortBuild(ev.key))
	c.record(history.TProbeHelpers, history.Info, ev.profile,
		fmt.Sprintf("Probe %s of %s started helpers on %s; nothing is loaded there, and they stop when the tool ends.", ev.req.Tool, ev.req.Engine, strings.Join(names, ", ")),
		names, "", map[string]any{"key": ev.key, "tool": ev.req.Tool, "engine": ev.req.Engine, "build": ev.req.Build, "helpers": helpers, "state": "started"})
	c.effects = append(c.effects, effHelperRun{job: job, key: ev.key, scope: ev.scope, req: ev.req, spec: spec, profile: ev.profile})
}

// helperProbed takes a helper job's end: its nodes are released as after a
// projection pass, a failed helper's node cools down, and the waiting script
// entries run again.
func (c *schedCore) helperProbed(e evHelperProbed) {
	ps := c.proj.passes[e.job]
	if ps == nil || !ps.helper {
		return
	}
	delete(c.proj.passes, e.job)
	c.keys.retire(e.job, c.now)
	for _, id := range ps.nodes {
		ns := c.nodes[id]
		if ns == nil || ns.projecting != e.job {
			continue
		}
		n, _ := c.node(id)
		ns.projecting = 0
		ns.passEnded = c.now
		ns.releasedAt, ns.expectStop, ns.heldChanged = c.now, !n.Local, c.now
		if !e.stopFrom.IsZero() && e.stopFrom.Before(c.now) {
			ns.releasedAt, ns.passEnded = e.stopFrom, e.stopFrom
		}
		if e.stopUnknown || slices.Contains(e.unstopped, id) {
			ns.agentHold = c.now.Add(passStopHold)
		}
	}
	for _, id := range e.failedNodes {
		ns := c.ns(id)
		ns.helperCool, ns.helperCoolWhy = c.now.Add(helperCooldown), helperReason(e, len(ps.nodes))
	}
	if e.reading != "" {
		// the node takes no new load for devicesReadHold: the script asks
		// again after it
		if ns := c.ns(e.reading); ns.agentHold.Before(c.now.Add(devicesReadHold)) {
			ns.agentHold = c.now.Add(devicesReadHold)
		}
	}
	if e.reading != "" || e.step == helperStepNotRun {
		// the probe never ran, through no fault of the script
		c.helpers.starts = slices.DeleteFunc(c.helpers.starts, func(s helperStart) bool { return s.job == e.job })
	}
	names := c.nodeNames(ps.nodes)
	peakMiB := (e.peakKiB + 1023) / 1024
	if e.err != nil {
		// the raw error (tool stderr, agent text, paths) goes to the log
		// only; the record, readable through the API, has the short reason
		reason := helperReason(e, len(ps.nodes))
		c.log.Warn("probe with helpers failed", "profile", ps.profile, "nodes", names, "peak_mib", peakMiB, "reason", reason, "err", e.err)
		c.record(history.TProbeHelpers, history.Warn, ps.profile,
			fmt.Sprintf("A probe with helpers on %s failed (%s).", strings.Join(names, ", "), reason), names, "",
			map[string]any{"state": "failed", "reason": reason, "failed_nodes": c.nodeNames(e.failedNodes), "peak_mib": peakMiB})
	} else {
		c.log.Info("probe with helpers finished", "profile", ps.profile, "nodes", names, "peak_mib", peakMiB)
		c.record(history.TProbeHelpers, history.Info, ps.profile,
			fmt.Sprintf("A probe with helpers on %s finished (the tool's peak was %d MiB); its helpers are stopped.", strings.Join(names, ", "), peakMiB), names, "",
			map[string]any{"state": "done", "peak_mib": peakMiB})
	}
	c.replanScripts()
}

// replanScripts makes every waiting script entry run its script again at
// the next pass (an asynchronous probe it waited for has its answer).
func (c *schedCore) replanScripts() {
	for _, e := range c.entries {
		if e.script != nil && !e.script.running {
			e.script.at = time.Time{}
		}
	}
	c.changed = true
}

// The steps of a helper job that can fail: the probeHelpers record's
// reason starts with one of them (docs/script-profiles.md).
const (
	helperStepPreflight = "preflight"      // the probe cannot run on this machine; no helper started
	helperStepLaunch    = "launch"         // a helper did not start: "launch: <reason code>"
	helperStepAddress   = "address"        // a helper reported no address
	helperStepNotRun    = "tool not run"   // the tool got no probe slot, or the sandbox refused it
	helperStepTool      = "tool"           // the tool failed: "tool: exit code N" when it exited
	helperStepGone      = "helper ended"   // a helper ended while the tool ran
	helperStepInternal  = "internal error" // the job panicked, or no agents
)

// launchCode is an agent's reason code as it is when it is a short
// snake_case code, else "other": the agent's free text never reaches the
// record.
func launchCode(r string) string {
	if len(r) == 0 || len(r) > 32 {
		return "other"
	}
	for _, c := range r {
		if (c < 'a' || c > 'z') && c != '_' {
			return "other"
		}
	}
	return r
}

// helperReason is a failed job's short reason: its step, the tool's exit
// code and the counts of helpers and failed nodes (named in failed_nodes).
func helperReason(e evHelperProbed, helpers int) string {
	step := cmp.Or(e.step, helperStepInternal)
	if e.exit >= 0 && step == helperStepTool {
		step = fmt.Sprintf("%s: exit code %d", step, e.exit)
	}
	return fmt.Sprintf("%s; %d helpers, %d failed", step, helpers, len(e.failedNodes))
}

// handleHelpers applies the helper events; false for any other event.
func (c *schedCore) handleHelpers(ev event) bool {
	switch e := ev.(type) {
	case evHelperWanted:
		c.helperWanted(e)
	case evHelperProbed:
		c.helperProbed(e)
	case evAsyncProbed:
		c.replanScripts()
	default:
		return false
	}
	return true
}

// execHelpers performs the helper effects; false for any other effect.
func (s *Scheduler) execHelpers(ef effect) bool {
	switch ef := ef.(type) {
	case effHelperHeld:
		s.async.hold(ef.key, ef.why, s.opts.Clock.Now().Add(helperRefusedFor))
	case effHelperRun:
		s.async.started(ef.key)
		s.goBg("scheduler.probe_helpers", func(ctx context.Context) {
			s.post(context.Background(), s.runHelperJob(ctx, ef))
		}, func(p any) {
			s.async.end(ef.key)
			s.post(context.Background(), evHelperProbed{job: ef.job, err: internalErr(p), stopUnknown: true, step: helperStepInternal, exit: -1})
		})
	default:
		return false
	}
	return true
}

// runHelperJob launches the helpers, runs the tool against them and stops
// them; the answer is cached (or the failure kept) before the event is made.
func (s *Scheduler) runHelperJob(ctx context.Context, ef effHelperRun) (ev evHelperProbed) {
	ev.job, ev.exit = ef.job, -1
	defer s.async.end(ef.key)
	w := s.opts.Workers
	if w == nil {
		ev.err, ev.step = errors.New("helpers need agents membership"), helperStepInternal
		return ev
	}
	var exitMu sync.Mutex
	exited := map[core.NodeID]bool{}
	defer func() {
		if s.opts.Clock != nil {
			ev.stopFrom = s.opts.Clock.Now()
		}
		ev.unstopped = stopPass(w, effProject{job: ef.job, spec: ef.spec})
		if ev.step == helperStepNotRun {
			// as a background probe without helpers: no failure is kept, but
			// the runs the job's end causes do not ask again at once. Held
			// from here, after the stop, which may take longer than the hold
			now := s.opts.Clock.Now()
			s.async.hold(ef.key, asyncNotRun, now.Add(s.async.notRunHold(ef.key, now)))
		}
	}()
	// checked again: the store or the sandbox may have changed since the
	// script's run; nothing is launched for a probe that cannot run
	if _, err := s.probes.preflight(withScopeOf(ctx, ef.scope), ef.req.Engine, ef.req.Build, ef.req.Tool, ef.req.Args, ef.req.MemoryMiB); err != nil {
		ev.err, ev.step = err, helperStepPreflight
		return ev
	}
	lctx, cancel := context.WithTimeout(ctx, max(s.cfg.Load().Defaults.WorkerStartTimeout, time.Second)+helperStartGrace)
	lr := w.Launch(lctx, ef.spec, func(r WorkerReport) {
		if r.Exit != nil {
			exitMu.Lock()
			defer supervise.Unlocked("scheduler", exitMu.Unlock)
			exited[r.Node] = true
		}
	})
	cancel()
	fkey := failureKey(ef.scope, ef.req.Engine, ef.req.Build, ef.req.Tool, "async", []string{ef.key})
	if lr.Reason != "" {
		ev.err = fmt.Errorf("helper on %s: %s: %s", lr.Node, lr.Reason, lr.Message)
		ev.step = helperStepLaunch + ": " + launchCode(lr.Reason)
		switch {
		case lr.Reason == agentproto.ReasonReadingDevices:
			ev.reading = lr.Node // as for every launch: held for a moment, no cooldown
		case lr.Reason == ReasonWorkerExited:
			// the helper's program exited at start: most likely its args,
			// which are the script's. The key keeps the failure; the node
			// gets no cooldown that would keep every script off it (S5)
			s.probes.noteFailure(fkey, ev.err)
		case lr.Node != "":
			ev.failedNodes = []core.NodeID{lr.Node} // refused, not ready, unreachable: the node
		}
		return ev
	}
	addrs := map[string]string{}
	for _, wt := range ef.spec.Workers {
		a, ok := lr.Addrs[wt.Node]
		if !ok {
			ev.failedNodes = []core.NodeID{wt.Node}
			ev.err = fmt.Errorf("helper %s on %s reported no address", wt.Role, wt.Node)
			ev.step = helperStepAddress
			return ev
		}
		addrs[wt.Role] = a
	}
	args := make([]string, len(ef.req.Args))
	for i, a := range ef.req.Args {
		args[i] = addrRef.ReplaceAllStringFunc(a, func(tok string) string {
			return addrs[strings.TrimSuffix(strings.TrimPrefix(tok, "{addr:"), "}")]
		})
	}
	out, ran, err := s.probes.probeRun(withPeakSink(withScopeOf(ctx, ef.scope), &ev.peakKiB), ef.req.Engine, ef.req.Build, ef.req.Tool, args, ef.req.MemoryMiB, helperSlotWait)
	if ran {
		s.async.toolRan(ef.key)
	}
	if err != nil {
		gone := func() map[core.NodeID]bool {
			exitMu.Lock()
			defer supervise.Unlocked("scheduler", exitMu.Unlock)
			return maps.Clone(exited)
		}()
		for _, id := range slices.Sorted(maps.Keys(gone)) {
			ev.failedNodes = append(ev.failedNodes, id) // the helper ended under the tool: its node is the cause
		}
		if len(ev.failedNodes) == 0 && ran { // a slot wait is no failure of the key
			s.probes.noteFailure(fkey, err)
		}
		ev.err = err
		var xe *exec.ExitError
		switch {
		case len(ev.failedNodes) > 0:
			ev.step = helperStepGone
		case !ran:
			ev.step = helperStepNotRun
		case errors.As(err, &xe) && xe.ExitCode() >= 0:
			ev.step, ev.exit = helperStepTool, xe.ExitCode()
		default:
			ev.step = helperStepTool
		}
		return ev
	}
	s.async.put(ef.key, out)
	return ev
}
