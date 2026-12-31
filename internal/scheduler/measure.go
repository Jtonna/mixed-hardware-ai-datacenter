package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Measurements of script instances (internal/measure). The core keeps one
// row per (measure key, node, engine, build): a script plan's measure_key,
// else "profile:<name>". A row is changed at four moments only: when a
// load becomes ready (the role's stated need, one more load), when the
// plan's on_ready reducer has read the serving role's log, when a memory
// kill ends a role (the kill and the need at the time), and when the
// instance ends (the peak its node gave up). Every change is queued in the
// needs outbox (needOp.measure) for the store and gets a new revision.
//
// A script reads rows with fleet.measured(); its run records which rows it read
// and at which revision (runHost.Measured). A waiting entry whose last
// plan read a row that has changed since is planned again at the next pass
// (scriptPlan sees its plan as old), so a plan that depends on a figure
// follows it. The core never uses a row for a decision itself: a role's
// need is what its plan says, so a measurement never lowers (or raises) a
// need unless the script's library decides so.

// MeasureStore keeps script measurements across restarts (measure.Store).
type MeasureStore interface {
	All() ([]measure.Row, []measure.Skipped, error)
	Put(measure.Row) error
}

// measureState is the core's rows.
type measureState struct {
	persist bool // a store is attached: changes are queued for it
	rows    map[measure.ID]measureEntry
	rev     uint64
	// endPending counts, per profile, the on_end calls of ended instances
	// whose result has not landed yet: a load of the profile waits for
	// them (scriptAdmit), so it is planned with what they learn.
	endPending map[string]int
}

// measureEntry is one row, its script view (measure.Row.ScriptDoc) and the
// revision of its last change. Entries are values: a change replaces the
// entry, so a snapshot shares nothing that changes.
type measureEntry struct {
	row measure.Row
	doc []byte
	rev uint64
}

// measureSnap is the rows as a script run sees them.
type measureSnap map[measure.ID]measureEntry

// measureReads are the rows a run read, at their revision (0: no row).
type measureReads map[measure.ID]uint64

// readLog collects a run's reads; fleet.measured() may be called from the run's
// goroutine only, but the log is read after the run on another.
type readLog struct {
	mu sync.Mutex
	m  measureReads
}

func (l *readLog) add(id measure.ID, rev uint64) {
	l.mu.Lock()
	defer supervise.Unlocked("scheduler", l.mu.Unlock)
	if l.m == nil {
		l.m = measureReads{}
	}
	l.m[id] = rev
}

func (l *readLog) take() measureReads {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer supervise.Unlocked("scheduler", l.mu.Unlock)
	return l.m
}

// Measured is script.MeasureReader for one run: the row as of the run's
// snapshot, its revision recorded.
func (h runHost) Measured(key, node, engine, digest string) []byte {
	id := measure.ID{Key: key, Node: node, Engine: engine, Digest: digest}
	e, ok := h.measures[id]
	if h.reads != nil {
		h.reads.add(id, e.rev)
	}
	if ok {
		return e.doc
	}
	// no row for these bytes yet: the peaks of the newest row of other
	// bytes, as the row will start with them (schedCore.measureRow)
	o, ok := h.measures.otherDigest(id)
	if !ok {
		return nil
	}
	if h.reads != nil {
		h.reads.add(o.row.ID, o.rev)
	}
	return o.row.PeaksOnly(id).ScriptDoc()
}

// otherDigest is the row of id's key, node and engine updated last, of
// other bytes (a build whose programs differ).
func (s measureSnap) otherDigest(id measure.ID) (measureEntry, bool) {
	var out measureEntry
	found := false
	for oid, e := range s {
		if oid.Key != id.Key || oid.Node != id.Node || oid.Engine != id.Engine || oid.Digest == id.Digest {
			continue
		}
		if !found || e.row.UpdatedAt.After(out.row.UpdatedAt) || e.row.UpdatedAt.Equal(out.row.UpdatedAt) && oid.Digest > out.row.Digest {
			out, found = e, true
		}
	}
	return out, found
}

// measureSnapshot is the rows for a script run.
func (c *schedCore) measureSnapshot() measureSnap { return maps.Clone(c.meas.rows) }

// restoreMeasures reads the stored rows (New, before Run). A store that
// cannot be read, or rows that cannot be used, only warn.
func (c *schedCore) restoreMeasures(st MeasureStore) {
	if st == nil {
		return
	}
	c.meas.persist = true
	rows, skipped, err := st.All()
	if err != nil {
		c.log.Warn("stored script measurements cannot be read; starting without them", "err", err)
		return
	}
	for _, s := range skipped {
		c.log.Warn("a stored script measurement was ignored", "row", s.ID.String(), "reason", s.Reason)
	}
	for _, r := range rows {
		c.setMeasure(r)
		if r.PeakMiB > 0 && r.Profile != "" { // known_peak_mib of plans and status (script.go)
			name := r.Profile
			if !r.Serves {
				name += "/" + r.Role
			}
			k := scriptPeakKey(name, r.NodeKind, r.Build)
			c.scriptPeaks[k] = max(c.scriptPeaks[k], r.PeakMiB)
		}
	}
	if len(rows) > 0 {
		c.log.Info("script measurements restored", "rows", len(rows))
	}
}

// setMeasure replaces r's row with a new revision.
func (c *schedCore) setMeasure(r measure.Row) uint64 {
	if c.meas.rows == nil {
		c.meas.rows = map[measure.ID]measureEntry{}
	}
	c.meas.rev++
	c.meas.rows[r.ID] = measureEntry{row: r, doc: r.ScriptDoc(), rev: c.meas.rev}
	return c.meas.rev
}

// putMeasure changes r's row: a new revision, the write queued, and the
// waiting plans that read the row made old.
func (c *schedCore) putMeasure(r measure.Row) {
	r.Schema, r.UpdatedAt = measure.Schema, c.now
	if err := measure.Check(r); err != nil {
		c.log.Warn("a script measurement was not kept", "row", r.ID.String(), "err", err)
		return
	}
	rev := c.setMeasure(r)
	c.boundMeasures(r.ID)
	if c.meas.persist {
		row := r
		c.needOps = append(c.needOps, needOp{measure: &row})
	}
	for _, e := range c.entries {
		if e.script == nil || e.script.running {
			continue
		}
		if seen, ok := e.script.reads[r.ID]; ok && seen != rev {
			c.staleScriptPlan(e, r.ID)
		}
	}
	c.changed = true
}

// boundMeasures keeps the rows in memory within the store's bounds
// (measure.MaxRowsPerKey per key, measure.MaxRows in all), dropping the
// rows updated longest ago as the store does, never kept (the row just
// written).
func (c *schedCore) boundMeasures(kept measure.ID) {
	drop := func(in func(measure.ID) bool, keep int) {
		var ids []measure.ID
		for id := range c.meas.rows {
			if in(id) {
				ids = append(ids, id)
			}
		}
		excess := len(ids) - keep
		if excess <= 0 {
			return
		}
		slices.SortFunc(ids, func(a, b measure.ID) int {
			return cmp.Or(c.meas.rows[a].row.UpdatedAt.Compare(c.meas.rows[b].row.UpdatedAt), cmp.Compare(a.String(), b.String()))
		})
		for _, id := range ids {
			if excess == 0 {
				break
			}
			if id != kept {
				delete(c.meas.rows, id)
				excess--
			}
		}
	}
	drop(func(id measure.ID) bool { return id.Key == kept.Key }, measure.MaxRowsPerKey)
	drop(func(measure.ID) bool { return true }, measure.MaxRows)
}

// staleScriptPlan makes e's plan stale: the next pass runs the script
// again (scriptPlan), and the old plan is not used meanwhile, neither to
// place nor to start on a claim (scriptStartOnClaim): its needs were made
// from the figures before the change.
func (c *schedCore) staleScriptPlan(e *entry, id measure.ID) {
	if e.script.stale {
		return
	}
	e.script.at, e.script.stale = time.Time{}, true
	c.log.Info("a measurement the script plan read has changed; planning again", "profile", e.prof.Name, "row", id.String())
}

// checkMeasureReads makes r old when a row it read changed while the
// script ran (scriptPlanned).
func (c *schedCore) checkMeasureReads(e *entry) {
	for id, seen := range e.script.reads {
		if c.meas.rows[id].rev != seen {
			c.staleScriptPlan(e, id)
			return
		}
	}
}

// measureKey is the key of plan's measurements for profile p.
func measureKey(p *core.Profile, plan script.Plan) string {
	if plan.MeasureKey != "" {
		return plan.MeasureKey
	}
	return script.DefaultKeyPrefix + p.Name
}

// measureRow is the row of role r of in, as stored, or a new one: with
// the peaks of the key's row of another build when there is one (a build
// change keeps the peaks, measure.Row.PeaksOnly).
func (c *schedCore) measureRow(in *inst, r script.Role) measure.Row {
	id := measure.ID{Key: measureKey(in.prof, in.script.plan), Node: r.Node, Engine: r.Engine, Digest: r.Digest}
	row, ok := c.meas.rows[id]
	out := row.row
	if !ok {
		out = measure.Row{ID: id}
		if o, ok := measureSnap(c.meas.rows).otherDigest(id); ok {
			out = o.row.PeaksOnly(id)
		}
	}
	out.Profile, out.Role, out.Serves, out.Build = in.prof.Name, r.Name, r.Serves, r.Build
	if k := c.kinds[core.NodeID(r.Node)]; k != "" {
		out.NodeKind = k
	}
	return out
}

// scriptMeasureReady counts a ready load in each role's row and, when the
// plan filters the serving role's log, hands the lines to on_ready
// (healthy calls it).
func (c *schedCore) scriptMeasureReady(in *inst) {
	if in.script == nil {
		return
	}
	for _, r := range in.script.plan.Roles {
		row := c.measureRow(in, r)
		row.Loads++
		row.Need, row.ReadyAt = measure.Need{DeviceMiB: r.Needs.DeviceMiB, RAMMiB: r.Needs.RAMMiB}, c.now
		c.putMeasure(row)
	}
	f := in.script.filter
	if f == nil {
		return
	}
	lines, dropped := f.Take()
	role := in.script.role
	row := c.measureRow(in, role)
	c.effects = append(c.effects, effScriptReduce{iid: in.iid, profile: in.prof.Name, file: in.modelFile(), src: in.prof.Script, req: scriptRequest(in.prof),
		nodes: c.scriptNodes(), measures: c.measureSnapshot(), lines: lines, need: role.Needs, id: row.ID,
		info: reduceInfo(in, row, dropped)})
}

// reduceInfo is the info a reducer of in is given: the lines dropped, the
// plan's reduce_args, the row as it was (as fleet.measured() gives it) and the
// roles with their addresses and the needs they are reserved at.
func reduceInfo(in *inst, row measure.Row, dropped int) script.ReduceInfo {
	roles := make([]script.ReduceRole, 0, len(in.script.plan.Roles))
	for _, r := range in.script.plan.Roles {
		roles = append(roles, script.ReduceRole{Name: r.Name, Node: r.Node, Addr: in.script.addrs[r.Name], Need: r.Needs})
	}
	return script.ReduceInfo{LinesDropped: dropped, Args: []byte(in.script.plan.ReduceArgs), Prior: row.ScriptDoc(), Roles: roles}
}

type (
	// effScriptReduce runs a plan's on_ready over its serving role's log
	// lines, off the loop.
	effScriptReduce struct {
		iid      uint64
		profile  string
		file     string // the instance's model file
		src      string
		req      script.Request
		nodes    []script.NodeFacts
		measures measureSnap
		lines    []string
		need     script.Need
		id       measure.ID
		info     script.ReduceInfo
		end      bool // on_end at the instance's end, else on_ready
		serving  bool // on_end while the instance serves (info.Serving)
	}
	evScriptReduced struct {
		iid     uint64
		profile string
		file    string // the effect's
		id      measure.ID
		lines   int
		dropped int
		res     script.Reduced
		err     error
		took    time.Duration
		end     bool
		serving bool
	}
)

func (effScriptReduce) isEffect() {}
func (evScriptReduced) isEvent()  {}

// execReduce runs on_ready off the loop, under the script limits.
func (s *Scheduler) execReduce(ef effScriptReduce) {
	s.goBg("scheduler.script_reduce", func(ctx context.Context) {
		t0 := time.Now()
		h := runHost{nodes: ef.nodes, shared: s.scriptHost, measures: ef.measures}
		var res script.Reduced
		var err error
		if ef.end {
			res, err = script.ReduceEnd(withProbeScope(ctx, ef.src), ef.src, ef.req, h, s.opts.Scripts.Limits, ef.lines, ef.need, ef.info)
		} else {
			res, err = script.Reduce(withProbeScope(ctx, ef.src), ef.src, ef.req, h, s.opts.Scripts.Limits, ef.lines, ef.need, ef.info)
		}
		s.post(context.Background(), ef.reduced(res, err, time.Since(t0)))
	}, func(p any) {
		s.post(context.Background(), ef.reduced(script.Reduced{}, internalErr(p), 0))
	})
}

func (ef effScriptReduce) reduced(res script.Reduced, err error, took time.Duration) evScriptReduced {
	return evScriptReduced{iid: ef.iid, profile: ef.profile, file: ef.file, id: ef.id, lines: len(ef.lines), dropped: ef.info.LinesDropped, res: res, err: err, took: took, end: ef.end, serving: ef.serving}
}

// scriptReduced keeps what on_ready made of the log. A failure keeps the
// row's last result and records the error; the instance is not touched
// either way. The row is kept even when the instance has gone meanwhile.
func (c *schedCore) scriptReduced(ev evScriptReduced) {
	if ev.serving {
		c.scriptServingReduced(ev)
		return
	}
	defer c.fileOfEvents(len(c.hist), ev.file)
	e, ok := c.meas.rows[ev.id]
	row := e.row
	if !ok {
		row = measure.Row{ID: ev.id, Profile: ev.profile}
	}
	nodes := []string{c.nodeName(core.NodeID(ev.id.Node))}
	if ev.end {
		if n, ok := c.meas.endPending[ev.profile]; ok {
			if c.meas.endPending[ev.profile] = n - 1; n <= 1 {
				delete(c.meas.endPending, ev.profile)
			}
		}
		c.changed = true // a load that waited for it can be planned now
		c.scriptReducedEnd(ev, row, nodes)
		return
	}
	row.Lines, row.LinesDropped = ev.lines, ev.dropped
	if ev.err != nil {
		msg := reduceErrText(ev.err)
		row.ReduceError = msg
		c.putMeasure(row)
		c.log.Warn("the script's on_ready failed; the measurement keeps its last result", "profile", ev.profile, "row", ev.id.String(), "err", msg)
		c.record(history.TLearnedNeed, history.Warn, ev.profile,
			fmt.Sprintf("The on_ready of %s failed on its load log (%s); the measurement keeps its last result.", ev.profile, msg),
			nodes, "", map[string]any{"measure": ev.id.String(), "reduce_error": msg})
		return
	}
	row.Reduced, row.ReducedAt, row.ReducedBy, row.ReduceError = ev.res.JSON, c.now, ev.profile, ""
	c.putMeasure(row)
	c.log.Info("load log reduced", "profile", ev.profile, "row", ev.id.String(), "lines", ev.lines, "dropped", ev.dropped, "took", ev.took)
	for _, w := range ev.res.Warnings {
		c.log.Warn("the script's on_ready warns", "profile", ev.profile, "row", ev.id.String(), "warning", w)
		c.record(history.TLearnedNeed, history.Warn, ev.profile, fmt.Sprintf("%s: %s", ev.profile, w), nodes, "",
			map[string]any{"measure": ev.id.String(), "warning": w})
	}
}

// scriptReducedEnd keeps what on_end made of the lines logged after
// ready, as scriptReduced keeps on_ready's: a failure keeps the last result.
func (c *schedCore) scriptReducedEnd(ev evScriptReduced, row measure.Row, nodes []string) {
	row.EndLines, row.EndLinesDropped = ev.lines, ev.dropped
	if ev.err != nil {
		msg := reduceErrText(ev.err)
		row.ReduceEndError = msg
		c.putMeasure(row)
		c.log.Warn("the script's on_end failed; the measurement keeps its last result", "profile", ev.profile, "row", ev.id.String(), "err", msg)
		c.record(history.TLearnedNeed, history.Warn, ev.profile,
			fmt.Sprintf("The on_end of %s failed on its log (%s); the measurement keeps its last result.", ev.profile, msg),
			nodes, "", map[string]any{"measure": ev.id.String(), "reduce_end_error": msg})
		return
	}
	row.SetReducedEnd(ev.profile, ev.res.JSON, c.now)
	row.ReduceEndError = ""
	c.putMeasure(row)
	c.log.Info("log since ready reduced", "profile", ev.profile, "row", ev.id.String(), "lines", ev.lines, "gave_way", ev.dropped, "took", ev.took)
	for _, w := range ev.res.Warnings {
		c.log.Warn("the script's on_end warns", "profile", ev.profile, "row", ev.id.String(), "warning", w)
		c.record(history.TLearnedNeed, history.Warn, ev.profile, fmt.Sprintf("%s: %s", ev.profile, w), nodes, "",
			map[string]any{"measure": ev.id.String(), "warning": w})
	}
}

// scriptEndReduce hands the lines the serving role logged after ready to
// the plan's on_end, off the loop (endScriptCycle calls it when the
// instance ends, before the peaks are written; the nodes are released
// without waiting for it). Nothing when the plan has no on_end.
func (c *schedCore) scriptEndReduce(in *inst) {
	f := in.script.filter
	if f == nil || !in.script.plan.OnEnd {
		return
	}
	lines, gaveWay := f.TakeAfter()
	role := in.script.role
	row := c.measureRow(in, role)
	if c.meas.endPending == nil {
		c.meas.endPending = map[string]int{}
	}
	c.meas.endPending[in.prof.Name]++
	c.effects = append(c.effects, effScriptReduce{iid: in.iid, profile: in.prof.Name, file: in.modelFile(), src: in.prof.Script, req: scriptRequest(in.prof),
		nodes: c.scriptNodes(), measures: c.measureSnapshot(), lines: lines, need: role.Needs, id: row.ID,
		end: true, info: reduceInfo(in, row, gaveWay)})
}

// ServingReduceEvery is how often, at most, a serving instance's on_end
// runs over the lines logged since ready (scriptServingReduce).
const ServingReduceEvery = 30 * time.Second

// scriptServingReduce runs the on_end of each ready instance whose plan has
// one, over the lines logged after ready so far, off the loop, under the
// same limits: when new lines matched since the last run, at most once per
// ServingReduceEvery, one at a time per instance. Its needs may raise the
// instance's reservation (scriptServingReduced). This is how a figure an
// engine logs while it serves, such as llama-server's context checkpoints,
// counts while the instance runs, as the scheduler's own host-memory term
// does for a llama profile (hostmem.go checkHostMemorySizes).
func (c *schedCore) scriptServingReduce() {
	for _, in := range c.insts {
		s := in.script
		if s == nil || in.state != stReady || !s.plan.OnEnd || s.filter == nil || s.servingBusy ||
			(!s.servingAt.IsZero() && c.now.Sub(s.servingAt) < ServingReduceEvery) || s.filter.Kept() == s.servingKept {
			continue
		}
		lines, gaveWay, kept := s.filter.PeekAfter()
		s.servingAt, s.servingKept, s.servingBusy = c.now, kept, true
		row := c.measureRow(in, s.role)
		info := reduceInfo(in, row, gaveWay)
		info.Serving = true
		c.effects = append(c.effects, effScriptReduce{iid: in.iid, profile: in.prof.Name, file: in.modelFile(), src: in.prof.Script, req: scriptRequest(in.prof),
			nodes: c.scriptNodes(), measures: c.measureSnapshot(), lines: lines, need: s.role.Needs, id: row.ID,
			end: true, serving: true, info: info})
	}
}

// scriptServingReduced applies what a serving instance's on_end returned:
// its needs raise the reservation of the roles they name, never lower it,
// as the scheduler raises a serving llama instance's host-memory term
// (hostmem.go: the term grows with the largest checkpoint logged, and
// what is reserved on the node follows it). A result that raises is
// stored as the row's reduced_end at once, so a plan made before the
// instance's last on_end lands (another profile on the same key, or this
// one after a restart) reads it; one that raises nothing is not stored
// (on_end at the end stores its own). Its warnings wait for that call,
// and the instance's processes are not touched. A raise that no longer
// fits is not acted on, as in Go: the node is held by the instance, the
// raised figure is what other placements see.
func (c *schedCore) scriptServingReduced(ev evScriptReduced) {
	in := c.instByIID(ev.iid)
	if in == nil || in.script == nil {
		return
	}
	in.script.servingBusy = false
	if ev.err != nil {
		c.log.Warn("the script's on_end failed on the lines so far; the reservation is unchanged", "profile", ev.profile, "err", reduceErrText(ev.err))
		return
	}
	if len(ev.res.Needs) == 0 || in.state != stReady {
		return
	}
	roles := slices.Clone(in.script.plan.Roles)
	raised := false
	for i, r := range roles {
		n, ok := ev.res.Needs[r.Name]
		if !ok {
			continue
		}
		if n.DeviceMiB > r.Needs.DeviceMiB || n.RAMMiB > r.Needs.RAMMiB {
			old := r.Needs
			roles[i].Needs = script.Need{DeviceMiB: max(n.DeviceMiB, old.DeviceMiB), RAMMiB: max(n.RAMMiB, old.RAMMiB)}
			raised = true
			c.log.Info("a serving instance's reservation raised by its on_end", "profile", ev.profile, "role", r.Name, "node", r.Node,
				"device_mib", roles[i].Needs.DeviceMiB, "was_device_mib", old.DeviceMiB, "ram_mib", roles[i].Needs.RAMMiB, "was_ram_mib", old.RAMMiB)
			if r.Name == in.script.role.Name {
				in.script.role.Needs = roles[i].Needs
			}
		}
	}
	if raised {
		in.script.plan.Roles = roles
		row := c.measureRow(in, in.script.role)
		if e, ok := c.meas.rows[row.ID]; ok {
			row = e.row
		}
		row.SetReducedEnd(ev.profile, ev.res.JSON, c.now)
		c.putMeasure(row)
	}
}

func orEmptyJSON(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("{}")
	}
	return b
}

// reduceErrText is a reducer failure as stored: the script's position and
// message.
func reduceErrText(err error) string {
	var se *script.Error
	if errors.As(err, &se) {
		return measure.Cut(string(se.Kind) + ": " + se.Error())
	}
	return measure.Cut(err.Error())
}

// noteScriptKill records a memory kill (the agent's watchdog or the OOM
// killer) of in's role on node: the kill and the role's stated need at the
// time go into the role's row. Any other exit records nothing. Whether the
// next plan asks for more is the script's decision.
// The node names the role: a plan runs at most one role per node
// (script.go checkPlan), so a row's kills and peaks, kept per node,
// are its role's (review S3).
func (c *schedCore) noteScriptKill(in *inst, node core.NodeID, ex *agentproto.ExitInfo) {
	if in.script == nil || ex == nil || (ex.Reason != agentproto.ExitWatchdog && ex.Reason != agentproto.ExitOOMKill) {
		return
	}
	for _, r := range in.script.plan.Roles {
		if core.NodeID(r.Node) != node {
			continue
		}
		row := c.measureRow(in, r)
		need := measure.Need{DeviceMiB: r.Needs.DeviceMiB, RAMMiB: r.Needs.RAMMiB}
		row.AddKill(measure.Kill{Reason: measure.Cut(ex.Reason), At: c.now, Need: need})
		c.putMeasure(row)
		c.killClearsCyclePeaks(in)
		c.log.Warn("script role killed for memory; recorded in its measurement", "profile", in.prof.Name, "role", r.Name, "node", node,
			"exit", ex.Reason, "device_mib", need.DeviceMiB, "ram_mib", need.RAMMiB, "row", row.ID.String())
		c.recordInst(in, history.TLearnedNeed, history.Warn,
			fmt.Sprintf("The %s role of %s on %s was ended by %s with a stated need of %d MiB device and %d MiB system memory; recorded for its script.",
				r.Name, in.prof.Name, c.nodeName(node), ex.Reason, need.DeviceMiB, need.RAMMiB),
			map[string]any{"measure": row.ID.String(), "exit": ex.Reason, "device_mib": need.DeviceMiB, "ram_mib": need.RAMMiB})
		return
	}
}

// killClearsCyclePeaks: a memory kill of in clears the cycle peak of
// every role's row, and the cycle it ends adds none, as a kill drops a
// llama profile's learned peaks (agents.go raiseNeedOnKill replaces the
// learned need).
func (c *schedCore) killClearsCyclePeaks(in *inst) {
	in.script.killed = true
	for _, r := range in.script.plan.Roles {
		row := c.measureRow(in, r)
		if row.CyclePeakMiB == 0 {
			continue
		}
		row.CyclePeakMiB, row.CyclePeakAt = 0, c.now
		c.putMeasure(row)
	}
}

// endScriptCycle stores the peak each role's node gave up for in after it
// was ready (endPeakCycle calls it when the instance ends): peak_mib (the
// highest), last_peak_mib, and cycle_peak_mib by the scheduler's rule
// (measure.Row.CyclePeakMiB: as endPeakCycle keeps a llama profile's).
func (c *schedCore) endScriptCycle(in *inst) {
	if in.script == nil || in.readyAt.IsZero() {
		return
	}
	c.scriptEndReduce(in)
	cycle := len(in.cyclePeak) > 0 && !in.script.killed // endPeakCycle: no cycle peaks, nothing changes
	normal := normalStop(in)
	for _, r := range in.script.plan.Roles {
		id := core.NodeID(r.Node)
		peak := in.cyclePeak[id]
		if r.Name == in.script.role.Name {
			peak = max(peak, in.script.peak)
		}
		row := c.measureRow(in, r)
		changed := false
		if peak > 0 {
			row.LastPeakMiB, row.PeakMiB, row.PeakAt = peak, max(row.PeakMiB, peak), c.now
			changed = true
		}
		if cycle {
			cp := in.cyclePeak[id]
			if !normal {
				cp = max(cp, row.CyclePeakMiB)
			}
			if cp != row.CyclePeakMiB {
				row.CyclePeakMiB, row.CyclePeakAt, changed = cp, c.now, true
			}
		}
		if changed {
			c.putMeasure(row)
		}
	}
}

// applyMeasureOps writes the queued rows. A failure only warns: the row
// stays in memory for this run.
func applyMeasureOps(st MeasureStore, ops []needOp, log *slog.Logger) {
	for _, op := range ops {
		if op.measure == nil || st == nil {
			continue
		}
		if err := st.Put(*op.measure); err != nil && log != nil {
			log.Warn("a script measurement was not saved; it is kept for this run only", "row", op.measure.ID.String(), "err", err)
		}
	}
}

// measureOpKey is what the needs writer merges a row's writes by.
func measureOpKey(id measure.ID) string {
	return "\x00measure\x00" + strings.Join([]string{id.Key, id.Node, id.Engine, id.Digest}, "\x00")
}

// scriptLogFilter is the log filter of in's serving role: nil when the
// plan has no log_match.
func (c *schedCore) scriptLogFilter(in *inst) *measure.Filter {
	if len(in.script.plan.LogMatch) == 0 {
		return nil
	}
	pats, err := script.CompileLogMatch(in.script.plan.LogMatch)
	if err != nil { // plan() compiled them already
		c.log.Warn("the plan's log_match does not compile; its log is not kept", "profile", in.prof.Name, "err", err)
		return nil
	}
	if in.script.plan.OnEnd {
		in.script.filter = measure.NewFilterAfter(pats) // the newest lines after ready, for on_end
	} else {
		in.script.filter = measure.NewFilter(pats)
	}
	return in.script.filter
}
