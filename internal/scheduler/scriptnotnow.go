package scheduler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Script nodes that take no new load now.
//
// A script sees every remote node the scheduler knows. One that takes no
// new load now is given with NodeFacts.NotNow (why) and nothing else:
// fleet.nodes() leaves it out, and naming it ends the run with a
// script.KindNotNow error. The request then waits, as a request for a busy
// placement waits, and the script runs again when the node's state changes
// (or after scriptReplan); or it is refused at once when the state does not
// pass by itself (excluded by config, paused by an operator, outside every
// tier), since waiting would end only at queue_timeout. "no node" is a name
// no node of the scheduler has, now or (pool) in its previous run.

// KnownAbsentView is implemented by a view that knows the machines of the
// scheduler's previous run whose agents have not registered again in this
// one (the pool, KnownFrom): they are not nodes of the view, but a script
// that names one waits for it instead of being refused.
type KnownAbsentView interface {
	KnownAbsent() []KnownAbsentNode
}

// KnownAbsentNode is a machine of the previous run not registered again.
type KnownAbsentNode struct {
	ID     core.NodeID
	Name   string
	Paused bool // paused by an operator
}

// The states of scriptNodeState that the queue and its tests tell apart.
const (
	notNowAbsent   = "its agent has not registered again since the scheduler started"
	notNowPaused   = "paused by an operator"
	notNowExcluded = "excluded by config"
)

// scriptNodeState says why node id takes no new script load now ("" when
// it does: it is listed in fleet.nodes()) and whether that state passes by
// itself (final: it does not). gone is true when the scheduler does not know
// the node at all.
func (c *schedCore) scriptNodeState(id core.NodeID) (why string, final, gone bool) {
	n, ok := c.node(id)
	if !ok {
		k, known := c.knownAbsent(id)
		switch {
		case !known:
			return "", false, true
		case k.Paused:
			return notNowPaused, true, false
		}
		if e, ex := c.cfg.ExcludedBy(id, k.Name); ex {
			return fmt.Sprintf("%s (exclude_nodes entry %q)", notNowExcluded, e), true, false
		}
		return notNowAbsent, false, false
	}
	if n.Local {
		// the scheduler's own machine is never a script node, and
		// scriptNotNowNodes never lists it; callers pass only ids a script
		// named, so this answers "not known" for completeness
		return "", false, true
	}
	if e, ex := c.cfg.ExcludedBy(n.ID, n.Hostname); ex {
		return fmt.Sprintf("%s (exclude_nodes entry %q)", notNowExcluded, e), true, false
	}
	switch c.unplaced[id] {
	case UnplacedNoTierMatch:
		return "it matches no tier (no_tier_match): it is outside the pool until a tier matches it", true, false
	case UnplacedBadFloor:
		return "its agent reports a bad watchdog floor (bad_floor): it is outside the pool until the agent reports another", true, false
	}
	if c.pausedNode(n) {
		return notNowPaused, true, false
	}
	ns := c.nodes[id]
	switch {
	case !c.fresh:
		return "the node view is not fresh", false, false
	case !n.Online:
		return "offline (its agent is lost)", false, false
	case n.Addr == "":
		return "it has no address yet", false, false
	case c.quarantined(id):
		return "quarantined after a failure", false, false
	case ns != nil && ns.settle == setFailed:
		return "its settle check failed", false, false
	case n.Paused:
		return "its unpause has not reached its agent yet", false, false
	case c.agentHeld(id):
		return "held after a refused or unconfirmed launch there", false, false
	case c.unplaced[id] != "":
		// the reason only: the agent's message (an address, a dial error
		// that changes every attempt) is for the operator's node list and
		// the log (scriptNotNow), not for a client's answer, and must not
		// make an unchanged state look changed
		return "unplaced: " + c.unplaced[id], false, false
	case c.passSettling(id):
		return "settling after a helper job (its memory figures are read again after the job's launch ended)", false, false
	case !c.eligible(id) || c.noNewLoad(id):
		return "it takes no new load now", false, false // a rule above does not name
	}
	if ev, _ := c.view.(EngineFactsView); ev != nil {
		if _, ok := ev.EngineFacts(id); !ok {
			return "it has no active agent", false, false
		}
	}
	return "", false, false
}

// knownAbsent finds id among the machines of the previous run not
// registered again.
func (c *schedCore) knownAbsent(id core.NodeID) (KnownAbsentNode, bool) {
	for _, k := range c.absent {
		if k.ID == id {
			return k, true
		}
	}
	return KnownAbsentNode{}, false
}

// scriptHostNodes is what a script run is given: the nodes that take new
// load (scriptNodes), then the known ones that do not (scriptNotNowNodes).
func (c *schedCore) scriptHostNodes() []script.NodeFacts {
	return append(c.scriptNodes(), c.scriptNotNowNodes()...)
}

// scriptNotNowNodes are the facts of the remote nodes the scheduler knows
// that take no new load now (NotNow set), sorted by id.
func (c *schedCore) scriptNotNowNodes() []script.NodeFacts {
	var out []script.NodeFacts
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || n.Local {
			continue
		}
		why, _, _ := c.scriptNodeState(id)
		if why == "" {
			continue
		}
		name := n.Hostname // as scriptNodes names it
		if ev, _ := c.view.(EngineFactsView); ev != nil {
			if f, ok := ev.EngineFacts(id); ok && f.Name != "" {
				name = f.Name
			}
		}
		out = append(out, script.NodeFacts{ID: string(id), Name: name, NotNow: why, Away: !n.Online})
	}
	for _, k := range c.absent {
		if _, ok := c.node(k.ID); !ok {
			why, _, _ := c.scriptNodeState(k.ID)
			out = append(out, script.NodeFacts{ID: string(k.ID), Name: k.Name, NotNow: why, Away: true})
		}
	}
	return out
}

// notNowNode is the node a script run's KindNotNow error names.
func notNowNode(err error) (core.NodeID, bool) {
	var se *script.Error
	if errors.As(err, &se) && se.Kind == script.KindNotNow && se.Node != "" {
		return core.NodeID(se.Node), true
	}
	return "", false
}

// scriptNotNow is the queue's answer to a run that named a node taking no
// new load: run again (the node's state changed since the run, or
// scriptReplan has passed), refuse (a state that does not pass by itself),
// or wait. It reports false when r's error is not KindNotNow.
func (c *schedCore) scriptNotNow(e *entry, r *scriptRun) bool {
	id, ok := notNowNode(r.err)
	if !ok {
		return false
	}
	why, final, gone := c.scriptNodeState(id)
	w := fmt.Sprintf("the script named node %s, which takes no new load now: %s", c.notNowName(id), why)
	if why != "" && e.notNowLogged != why {
		e.notNowLogged = why
		c.log.Info("script load waits for a node that takes no new load now", "profile", e.prof.Name, "instance_key", e.key, "node", c.notNowName(id),
			"state", why, "detail", c.unplacedMsg[id])
	}
	switch {
	case gone || why == "" || why != r.notNowWhy:
		// the node's state changed: run the script again now, unless a run
		// is under way already (scriptPlan started it with newer facts)
		if !r.running {
			e.script = nil
			c.scriptPlan(e)
		}
		if why == "" || gone {
			w = "the profile script is running"
		}
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+w)
		c.scriptTimeout(e, w)
	case final && why == notNowPaused:
		// as a forced node: refused at arrival, kept waiting once waiting;
		// the pause does not stop the grace of a node that is also offline
		// or absent (kind llama's failFastForced ignores a pause)
		if c.refusePausedArrivals(e, id, r) {
			return true
		}
		if err := c.scriptGoneErr(e.prof, id); err != nil {
			c.failGone(e, r, id, why, err)
			return true
		}
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+w)
		c.scriptTimeout(e, w)
	case final:
		c.refuseScript(e, c.notNowRefusal(e.prof, id, why), r)
	case c.scriptGoneErr(e.prof, id) != nil:
		c.failGone(e, r, id, why, c.scriptGoneErr(e.prof, id))
	default: // scriptPlan re-runs the script every scriptReplan meanwhile
		c.noteHeld(e, heldNoPlan, nil, heldPrefix+w)
		c.scriptTimeout(e, w)
	}
	return true
}

// notNowRefusal is the refusal for a named node whose state does not pass
// by itself: a pause lasts until the operator unpauses (as forcedPausedErr,
// with Retry-After), an exclusion or a missing tier until a config or
// agent change (as excludedForcedErr: no Retry-After).
func (c *schedCore) notNowRefusal(p *core.Profile, id core.NodeID, why string) *Error {
	msg := fmt.Sprintf("profile %s: the script named node %s, which takes no new load: %s; it cannot start until that changes, so this fails now instead of waiting for queue_timeout",
		p.Name, c.notNowName(id), why)
	if why == notNowPaused {
		return err503(ReasonForcedUnavailable, msg, queueRetryAfter)
	}
	if strings.HasPrefix(why, notNowExcluded) {
		return &Error{Status: http.StatusServiceUnavailable, Reason: ReasonNodeExcluded, Message: msg}
	}
	return &Error{Status: http.StatusServiceUnavailable, Reason: ReasonForcedUnavailable, Message: msg}
}

// notNowName is node id's name for a message.
func (c *schedCore) notNowName(id core.NodeID) string {
	if _, ok := c.node(id); ok {
		return c.nodeName(id)
	}
	name := ""
	if k, ok := c.knownAbsent(id); ok {
		name = k.Name
	} else if l, ok := c.scriptLeft[id]; ok {
		name = l.name
	}
	if name == "" || name == string(id) {
		return string(id)
	}
	return name + " (" + string(id) + ")"
}

// trackScriptGone keeps, for every remote node of the view and every known
// machine not registered again, since when it has been continuously
// offline or absent in a live view: the timer of a forced node
// (trackForced, design 8.4), so a script that names a node fails after
// forced_node_grace exactly as a kind llama profile that forces it. Stale
// time never counts; a feed reconnect restarts the clock.
func (c *schedCore) trackScriptGone(reconnected bool) {
	if c.scriptGone == nil {
		c.scriptGone = map[core.NodeID]time.Time{}
	}
	gone := map[core.NodeID]bool{}
	if c.fresh {
		for id, n := range c.raw {
			if !n.Local && !n.Online {
				gone[id] = true
			}
		}
		for _, k := range c.absent {
			if _, ok := c.raw[k.ID]; !ok {
				gone[k.ID] = true
			}
		}
	}
	c.trackScriptLeft() // before the clocks of nodes no longer offline or absent go
	for id := range c.scriptGone {
		if !gone[id] {
			delete(c.scriptGone, id)
		}
	}
	for id := range gone {
		if since, ok := c.scriptGone[id]; !ok || since.IsZero() || reconnected {
			c.scriptGone[id] = c.now
		}
	}
}

// scriptGoneErr is the fail-fast of a script's named node that has been
// offline or absent for forced_node_grace: the error a forced node gets
// (forcedGoneErr), with the node named. Nil when the grace has not passed.
func (c *schedCore) scriptGoneErr(p *core.Profile, id core.NodeID) *Error {
	since, ok := c.scriptGone[id]
	if l, left := c.scriptLeft[id]; !ok && left {
		since, ok = l.at, true
	}
	if !ok || !c.fresh || c.now.Sub(since) < c.cfg.Defaults.ForcedNodeGrace {
		return nil
	}
	state := forcedOffline
	if _, inView := c.node(id); !inView {
		state = forcedAbsent
	}
	return err503(ReasonForcedUnavailable,
		fmt.Sprintf("node %s named by the script is %s (for %v); profile %s cannot start until it is back, so this fails now instead of waiting for queue_timeout",
			c.notNowName(id), c.say(state), c.now.Sub(since).Round(time.Second), p.Name), queueRetryAfter)
}

// refusePausedArrivals refuses the waiters of e that arrived since its last
// queue pass when node id is paused by an operator, as forcedPausedErr
// refuses a kind llama request for a paused forced node at arrival; a
// waiter that was already waiting when the node was paused keeps waiting
// and is served after the unpause (request.go:186-193; a roll-out canary
// pauses a node for minutes). True when no waiter is left (the entry is
// answered and gone).
func (c *schedCore) refusePausedArrivals(e *entry, id core.NodeID, r *scriptRun) bool {
	var keep, arrived []*waiter
	for _, w := range e.waiters {
		if w.scriptJudged {
			keep = append(keep, w)
		} else {
			arrived = append(arrived, w)
		}
	}
	if len(arrived) == 0 {
		return false
	}
	err := c.notNowRefusal(e.prof, id, notNowPaused)
	if len(keep) == 0 {
		c.refuseScript(e, err, r)
		return true
	}
	c.log.Warn("script node paused; refused the requests that arrived", "profile", e.prof.Name, "instance_key", e.key, "node", c.notNowName(id),
		"refused", len(arrived), "waiting", len(keep))
	e.waiters = keep
	c.failAll(arrived, err)
	return false
}

// leftNode is a remote node that left the view: its name and when.
type leftNode struct {
	name string
	at   time.Time
}

// scriptLeftKeep is how long a node that left the view is remembered: a
// script that names it meanwhile is answered as for an absent forced node
// (waits until forced_node_grace from its leaving, then 503
// forced_unavailable "absent"), never "the script failed (invalid): no
// node" for a node that existed. After it, the name is unknown again.
const scriptLeftKeep = time.Hour

// trackScriptLeft records, in a live view, the remote nodes and known
// machines of the last live view that are in neither list now (removed by
// the owner, left), and forgets one that is back or older than
// scriptLeftKeep.
func (c *schedCore) trackScriptLeft() {
	if c.scriptLeft == nil {
		c.scriptLeft = map[core.NodeID]leftNode{}
	}
	if !c.fresh {
		return // a stale view says nothing about who left
	}
	now := map[core.NodeID]string{}
	for id, n := range c.raw {
		if !n.Local {
			now[id] = n.Hostname
		}
	}
	for _, k := range c.absent {
		if _, ok := now[k.ID]; !ok {
			now[k.ID] = k.Name
		}
	}
	for id, name := range c.prevRemote {
		if _, ok := now[id]; !ok {
			if _, seen := c.scriptLeft[id]; !seen {
				// one already offline or absent keeps its clock: it has
				// been gone since then, as a forced name's timer runs on
				// through its removal
				at := c.now
				if since, ok := c.scriptGone[id]; ok {
					at = since
				}
				c.scriptLeft[id] = leftNode{name: name, at: at}
			}
		}
	}
	for id, l := range c.scriptLeft {
		if _, back := now[id]; back || c.now.Sub(l.at) > scriptLeftKeep {
			delete(c.scriptLeft, id)
		}
	}
	c.prevRemote = now
}

// leftNamed is the node that left the view a script run's "no node" error
// names (by id, else by name; "" when none).
func (c *schedCore) leftNamed(err error) core.NodeID {
	var se *script.Error
	if !errors.As(err, &se) || se.Kind != script.KindInvalid || se.Missing == "" {
		return ""
	}
	if _, ok := c.scriptLeft[core.NodeID(se.Missing)]; ok {
		return core.NodeID(se.Missing)
	}
	var found core.NodeID
	for id, l := range c.scriptLeft {
		if l.name == se.Missing && (found == "" || id < found) {
			found = id
		}
	}
	return found
}

// scriptLeftWait is the queue's answer to a run that named a node which
// left the view: as kind llama for an absent forced node, wait until
// forced_node_grace from its leaving, then refuse with the forced-node
// error; run again at once when it is back. False when r's error is not
// such a "no node".
func (c *schedCore) scriptLeftWait(e *entry, r *scriptRun) bool {
	id := r.leftNode
	if id == "" {
		return false
	}
	if _, left := c.scriptLeft[id]; !left {
		if !r.running { // back (or forgotten): the script decides again
			e.script = nil
			c.scriptPlan(e)
		}
		c.scriptTimeout(e, "the profile script is running")
		return true
	}
	if err := c.scriptGoneErr(e.prof, id); err != nil {
		c.log.Warn("script node unavailable; failing the request", "profile", e.prof.Name, "instance_key", e.key, "node", c.notNowName(id),
			"state", c.say(forcedAbsent), "for", c.now.Sub(c.scriptLeft[id].at).Round(time.Second), "waiters", len(e.waiters))
		c.refuseScript(e, err, r)
		return true
	}
	w := fmt.Sprintf("the script named node %s, which is %s", c.notNowName(id), c.say(forcedAbsent))
	c.noteHeld(e, heldNoPlan, nil, heldPrefix+w)
	c.scriptTimeout(e, w)
	return true
}

// planNotNow is the plan check's answer to a run that named a node taking
// no new load (not_now) or a node that left the view, as the queue would
// answer a request arriving now (scriptNotNow, scriptLeftWait): reject for
// a state that refuses at arrival (paused, excluded, outside every tier)
// and for a node gone past forced_node_grace, queue otherwise; also queue
// when the node's state changed since the run (it takes new load again, or
// left), since a request would run the script again. ok is false for any
// other error, which stays the script's failure.
func (c *schedCore) planNotNow(p *core.Profile, runErr error) (PlanAction, string, bool) {
	id, ok := notNowNode(runErr)
	if !ok {
		if id = c.leftNamed(runErr); id == "" {
			return "", "", false
		}
		if ge := c.scriptGoneErr(p, id); ge != nil {
			return PlanReject, ge.Message, true
		}
		return PlanQueue, fmt.Sprintf("the script named node %s, which is %s", c.notNowName(id), c.say(forcedAbsent)), true
	}
	why, final, gone := c.scriptNodeState(id)
	switch {
	case gone || why == "":
		return PlanQueue, fmt.Sprintf("node %s changed state while the script ran (it said: takes no new load now); a request runs the script again", c.notNowName(id)), true
	case final:
		return PlanReject, c.notNowRefusal(p, id, why).Message, true
	}
	if ge := c.scriptGoneErr(p, id); ge != nil {
		return PlanReject, ge.Message, true
	}
	return PlanQueue, fmt.Sprintf("the script named node %s, which takes no new load now: %s", c.notNowName(id), why), true
}

// failGone answers e with err, the forced-node fail-fast of node id (gone
// past forced_node_grace), with its WARN line.
func (c *schedCore) failGone(e *entry, r *scriptRun, id core.NodeID, state string, err *Error) {
	since := c.scriptGone[id]
	if since.IsZero() {
		since = c.scriptLeft[id].at
	}
	c.log.Warn("script node unavailable; failing the request", "profile", e.prof.Name, "instance_key", e.key, "node", c.notNowName(id),
		"state", state, "for", c.now.Sub(since).Round(time.Second), "waiters", len(e.waiters))
	c.refuseScript(e, err, r)
}

// The states of a node a script names, in their fleet wording; c.say gives
// the wording of membership agents ("absent from the pool").
const (
	forcedAbsent  = "absent from the fleet"
	forcedOffline = "offline in the fleet"
)
