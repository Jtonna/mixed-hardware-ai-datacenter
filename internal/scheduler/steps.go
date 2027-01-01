package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/logschema"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The steps of a load in the log: one line per step, from the queue entry to
// the unload, each with the load's instance_key (trace.go). LogLoadStep
// writes them all, here and in the pool. docs/runbook.md "The steps of a
// load" lists the steps and their fields.
//
// Never in a step line: prompts, completions, request bodies, headers, keys,
// client names or addresses, commands, environment values, script text or
// what a script says, script options, engine output. A node is named by its
// id only (stepReason puts ids for the names in a message).

// LoadStepMsg is the message of every step line.
const LoadStepMsg = "load step"

// The steps.
const (
	StepQueued        = "queued"
	StepPlanned       = "planned"
	StepEvicting      = "evicting"
	StepPlaced        = "placed"
	StepLaunch        = "launch"
	StepHelpersReady  = "helpers_ready"
	StepServerStarted = "server_started"
	StepReady         = "ready"
	StepFailed        = "failed"
	StepReturned      = "returned"
	StepStopping      = "stopping"
	StepUnloaded      = "unloaded"
	StepDropped       = "dropped"
)

// The outcomes of a step.
const (
	StepOK        = "ok"
	StepFail      = "failed"
	StepRefused   = "refused"
	StepCancelled = "cancelled"
)

// maxStepReason bounds a step's reason, in characters.
const maxStepReason = 300

// LoadStep is one step line. Reason is written when the outcome is not ok;
// its text must have the launch keys masked and nodes by id already.
type LoadStep struct {
	Step, Key, Profile, Outcome string
	Took                        time.Duration
	Reason                      string
}

// LogLoadStep writes s with the step's own fields.
func LogLoadStep(log *slog.Logger, s LoadStep, fields ...any) {
	level := slog.LevelInfo
	switch {
	case s.Outcome == StepOK || s.Outcome == StepCancelled || s.Step == StepReturned:
	case s.Step == StepFailed || s.Step == StepUnloaded:
		level = slog.LevelError
	default:
		level = slog.LevelWarn
	}
	attrs := []any{"step", s.Step, "instance_key", s.Key, "profile", s.Profile, "outcome", s.Outcome, "took_s", stepSecs(s.Took)}
	if s.Outcome != StepOK {
		attrs = append(attrs, "reason", cutText(logschema.HideDetail(s.Reason), maxStepReason))
	}
	log.Log(context.Background(), level, LoadStepMsg, append(attrs, fields...)...)
}

func stepSecs(d time.Duration) float64 { return math.Round(max(d, 0).Seconds()*1000) / 1000 }

func cutText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// stepReason is s for a step line: in's launch keys masked (in may be nil),
// and each node name replaced by the node's id.
func (c *schedCore) stepReason(in *inst, s string) string {
	if s == "" {
		return ""
	}
	s = MaskKeys(s, launchKeys(in))
	type named struct{ name, id string }
	var ns []named
	add := func(name string, id core.NodeID) {
		if name != "" && name != string(id) && strings.Contains(s, name) {
			ns = append(ns, named{name, string(id)})
		}
	}
	ev, _ := c.view.(EngineFactsView)
	for id, n := range c.raw {
		add(n.Hostname, id)
		if ev != nil {
			if f, ok := ev.EngineFacts(id); ok {
				add(f.Name, id)
			}
		}
	}
	for _, k := range c.absent {
		add(k.Name, k.ID)
	}
	for id, l := range c.scriptLeft {
		add(l.name, id)
	}
	sort.Slice(ns, func(i, j int) bool {
		if len(ns[i].name) != len(ns[j].name) {
			return len(ns[i].name) > len(ns[j].name)
		}
		return ns[i].id < ns[j].id
	})
	for _, n := range ns {
		s = replaceWord(s, n.name, n.id)
	}
	return s
}

// replaceWord replaces w in s where it stands alone, not inside a longer
// name.
func replaceWord(s, w, with string) string {
	in := func(b byte) bool {
		return b == '-' || b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		j := strings.Index(s[i:], w)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		end := j + len(w)
		b.WriteString(s[i:j])
		if j > 0 && in(s[j-1]) || end < len(s) && in(s[end]) {
			b.WriteString(w)
		} else {
			b.WriteString(with)
		}
		i = end
	}
	return b.String()
}

// waiterIDs are the request ids of the waiters that have one: the first
// maxCauseIDs, and how many there are.
func waiterIDs(ws []*waiter) (ids []int64, n int) {
	for _, w := range ws {
		if w.reqID != 0 {
			n++
			if len(ids) < maxCauseIDs {
				ids = append(ids, w.reqID)
			}
		}
	}
	return ids, n
}

// requestFields names the waiting requests on a step line; none when no
// waiter has an id (POST /api/load).
func requestFields(ws []*waiter) []any {
	ids, n := waiterIDs(ws)
	if n == 0 {
		return nil
	}
	return []any{"request_ids", ids, "request_count", n}
}

func (c *schedCore) entryStep(e *entry, step, outcome string, took time.Duration, reason string, fields ...any) {
	LogLoadStep(c.log, LoadStep{Step: step, Key: e.key, Profile: e.prof.Name, Outcome: outcome, Took: took, Reason: reason}, fields...)
}

func (c *schedCore) instStep(in *inst, step, outcome string, took time.Duration, reason string, fields ...any) {
	LogLoadStep(c.log, LoadStep{Step: step, Key: in.key, Profile: in.prof.Name, Outcome: outcome, Took: took, Reason: c.stepReason(in, reason)}, fields...)
}

// ---- the queue entry ----

// stepPlanned logs the result of a script's run: the entry's first and each
// changed one (a waiting script runs again every scriptReplan).
func (c *schedCore) stepPlanned(e *entry, r *scriptRun) {
	outcome, reason := StepOK, ""
	var fields []any
	if r.err != nil {
		// the kind and the place only: the message is the script's own words
		outcome, reason = StepFail, "the script's run failed"
		var se *script.Error
		if errors.As(r.err, &se) {
			reason = "script: " + string(se.Kind)
			if se.Kind == script.KindFail || se.Kind == script.KindNotNow {
				outcome = StepRefused
			}
			if se.Node != "" {
				fields = append(fields, "node_id", se.Node)
			}
			if se.Pos != "" {
				fields = append(fields, "pos", se.Pos)
			}
		}
	} else {
		roles := make([]string, len(r.plan.Roles))
		for i, ro := range r.plan.Roles {
			roles[i] = fmt.Sprintf("%s=%s/%s@%s", ro.Name, ro.Engine, ro.Build, ro.Node)
		}
		fields = append(fields, "roles", roles)
	}
	sum := sha256.Sum256([]byte(e.prof.Script))
	fields = append(fields, "script", hex.EncodeToString(sum[:])[:12])
	if sig := fmt.Sprint(outcome, reason, fields); sig != e.plannedLogged {
		e.plannedLogged = sig
		c.entryStep(e, StepPlanned, outcome, r.took, reason, append(fields, "config_revision", c.cfg.Revision)...)
	}
}

// entryEnd is how a queue entry ended without a load of its own.
type entryEnd struct {
	outcome, reason string
	servedBy        string // the key of the loaded instance that took its requests
	ws              []*waiter
}

// endEntry says how e ends, before deleteEntry logs it; the first word
// stands. ws are its requests.
func (e *entry) endEntry(outcome, reason string, ws []*waiter) {
	if e.end == nil {
		e.end = &entryEnd{outcome: outcome, reason: reason, ws: ws}
	}
}

// refuseEntry is endEntry for the answer err.
func (c *schedCore) refuseEntry(e *entry, err *Error, ws []*waiter) {
	outcome, reason := StepRefused, string(err.Reason)
	if err.Reason == ReasonUnloaded || err.Reason == ReasonShuttingDown {
		outcome = StepCancelled
	}
	if err.Reason != ReasonSameBuild { // the load gate's text can name a file
		reason += ": " + err.Message
	}
	e.endEntry(outcome, c.stepReason(nil, reason), ws)
}

// servedEntry: the loaded instance in takes ws, e's last requests; no load is
// started.
func (c *schedCore) servedEntry(e *entry, in *inst, ws []*waiter) {
	e.end = &entryEnd{outcome: StepOK, servedBy: in.key, ws: ws}
}

// stepDropped logs the end of an entry no load was started for.
func (c *schedCore) stepDropped(e *entry) {
	if e.started || e.dropLogged {
		return
	}
	e.dropLogged = true
	e.endEntry(StepCancelled, "every client left", nil)
	fields := requestFields(e.end.ws)
	if e.end.servedBy != "" {
		fields = append(fields, "served_by", e.end.servedBy)
	}
	c.entryStep(e, StepDropped, e.end.outcome, c.now.Sub(e.created), e.end.reason, fields...)
}

// ---- the instance ----

// fault is what ended an instance, as its failed, returned or unloaded step
// names it.
type fault struct {
	node core.NodeID
	exit string // the reason word of the program's exit (watchdog and oom_kill: killed for memory)
	text string
}

func (f fault) fields() []any {
	var out []any
	if f.node != "" {
		out = append(out, "node_id", string(f.node))
	}
	if f.exit != "" {
		out = append(out, "exit_reason", f.exit)
	}
	return out
}

// agentText is what a step says of an agent's refusal or exit: the reason
// word, with the agent's message only where that is made of figures and
// states. The other messages can quote an argument, a path or the program's
// output.
func agentText(reason, message string) string {
	switch reason {
	case agentproto.ReasonLowMemory, agentproto.ReasonWouldNotFit, agentproto.ReasonBusy, agentproto.ReasonPaused,
		agentproto.ReasonReadingDevices, agentproto.ReasonModelSourceUnreachable,
		agentproto.ExitWatchdog, agentproto.ExitOOMKill, agentproto.ExitLeaseExpired:
		if message != "" {
			return reason + ": " + message
		}
	}
	return reason
}

// exitText is how a serving program ended, for a step.
func exitText(st instance.ExitStatus) string {
	if st.Reason != "" {
		ei := hostExitInfo(st)
		st.Reason = agentText(ei.Reason, ei.Message)
	}
	return st.String()
}

// exitWord is the reason word of a serving program's exit: the agent's, else
// (a program of the scheduler's machine) its exit code or signal.
func exitWord(st instance.ExitStatus) string {
	if st.Reason != "" {
		return hostExitInfo(st).Reason
	}
	return instance.ExitStatus{Code: st.Code, Signal: st.Signal}.String()
}

// servingNode is the node in serves from.
func servingNode(in *inst) core.NodeID {
	if in.script != nil {
		return core.NodeID(in.script.role.Node)
	}
	return in.placement.Host
}

// startError is why a serving launch could not be started, without the text
// of an error that can quote the command.
func startError(err error) string {
	var lr *LaunchRefused
	switch {
	case errors.As(err, &lr):
		return "the launch was refused: " + agentText(lr.Reason, lr.Message)
	case strings.HasPrefix(err.Error(), ReasonAgentUnreachable+":"):
		return ReasonAgentUnreachable
	}
	return "the program could not be started"
}

// stepPlaced logs the placement of a new instance.
func (c *schedCore) stepPlaced(in *inst, need, roles int) {
	c.instStep(in, StepPlaced, StepOK, c.now.Sub(in.entryCreated), "",
		append([]any{"nodes", nodeIDStrings(in.nodeIDs()), "need_mib", need, "roles", roles}, requestFields(in.waiters)...)...)
}

// stepFailed logs the end of a load that failed (StepFailed) or went back to
// the queue (StepReturned); ws are the requests that waited for it.
func (c *schedCore) stepFailed(in *inst, step, outcome, reason string, ws []*waiter) {
	in.over = true
	fields := append([]any{"phase", in.phase.String()}, in.fault.fields()...)
	c.instStep(in, step, outcome, c.now.Sub(in.created), reason, append(fields, requestFields(ws)...)...)
}

// stopWhy is stopReasonOf as the stopping and unloaded steps say it.
func (c *schedCore) stopWhy(in *inst) string {
	switch r := c.stopReasonOf(in); {
	case r == "ttl":
		return "idle"
	case r == "admin":
		return "api"
	case strings.HasPrefix(r, "evicted for "):
		return "evicted"
	case strings.HasPrefix(r, "force unload"):
		return "force_unload"
	case r == "child exited":
		return "server_exited"
	default: // node loss, shutdown, load failed, worker exited
		return strings.ReplaceAll(r, " ", "_")
	}
}

// stopFields are the fields of the stopping and unloaded steps.
func (c *schedCore) stopFields(in *inst) []any {
	why := c.stopWhy(in)
	fields := []any{"why", why}
	if why == "evicted" {
		fields = append(fields, "evicted_for", strings.TrimPrefix(c.stopReasonOf(in), "evicted for "), "evicted_for_key", in.victimKey)
	}
	loaded := 0.0
	if !in.readyAt.IsZero() {
		loaded = stepSecs(c.now.Sub(in.readyAt))
	}
	return append(fields, "loaded_s", loaded, "requests_served", in.served)
}

// stepUnloaded logs the end of an instance: of every one whose server ran,
// and of one stopped before that which has no failed or returned step.
func (c *schedCore) stepUnloaded(in *inst) {
	if in.over && !in.childRan {
		return
	}
	outcome, reason := StepOK, ""
	why := c.stopWhy(in)
	switch {
	case in.over: // its failed or returned step says why
	case why == "node_loss" || why == "worker_exited" || why == "server_exited":
		outcome, reason = StepFail, in.fault.text
	case in.readyAt.IsZero():
		outcome, reason = StepCancelled, "stopped while loading: "+why
	}
	var took time.Duration
	if !in.stopAt.IsZero() {
		took = c.now.Sub(in.stopAt)
	}
	fields := c.stopFields(in)
	if in.exitWord != "" {
		fields = append(fields, "exit", in.exitWord)
	}
	if outcome == StepFail {
		fields = append(fields, in.fault.fields()...)
	}
	c.instStep(in, StepUnloaded, outcome, took, reason, fields...)
}
