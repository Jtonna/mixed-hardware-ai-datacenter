package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// Transaction ids for tracing (observability plan, section e). A request
// keeps the id the request log gave it at the front door (usage row id); an
// instance key is made with the queue entry and is the same in the queue, the
// plan, every try of the load, serving and the unload, so every log line,
// launch, event and request of that load can carry it. A load
// started for waiting requests names them as its cause. None of this changes
// a scheduling decision.

type requestIDKey struct{}

// WithRequestID returns ctx carrying the request log's id of a request
// (usage row id); AcquireFor copies it onto the waiter. 0 is no id.
func WithRequestID(ctx context.Context, id int64) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestIDFrom is the id WithRequestID put on ctx, 0 when none.
func RequestIDFrom(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	id, _ := ctx.Value(requestIDKey{}).(int64)
	return id
}

// instanceKey is unique across restarts: the queue entry's creation time in
// unix ms plus its queue number (which restarts from 1 with the scheduler).
func instanceKey(at time.Time, seq uint64) string {
	return fmt.Sprintf("in-%d-%d", at.UnixMilli(), seq)
}

// maxCauseIDs bounds request_ids on one event (a burst of queued requests).
const maxCauseIDs = 50

// causeData adds the requests a load was started for: cause_request_id (the
// first waiter with a request id), request_ids (the first maxCauseIDs such
// waiters) and request_count (all of them). A load asked for by POST
// /api/load has none and gets none of these fields.
func causeData(in *inst, data map[string]any) {
	ids, n := waiterIDs(in.waiters)
	if n == 0 {
		return
	}
	data["cause_request_id"] = ids[0]
	data["request_ids"] = ids
	data["request_count"] = n
}

// instanceKeyOfSession is the key of the instance whose load session is s,
// "" when none is current.
func (c *schedCore) instanceKeyOfSession(s string) string {
	if s == "" {
		return ""
	}
	for _, in := range c.insts {
		if in.sessionID == s {
			return in.key
		}
	}
	return ""
}

// historyServingLaunchFailed records a serving launch that failed before its
// process ran (history.TWorkerLaunchFailed, as for a role that does not
// serve): the load has no session yet, so no loadFinished says it.
func (c *schedCore) historyServingLaunchFailed(in *inst, err error) {
	reason, msg := "start_failed", startError(err)
	var lr *LaunchRefused
	switch {
	case errors.As(err, &lr):
		reason, msg = lr.Reason, lr.Message
	case msg == ReasonAgentUnreachable:
		reason, msg = msg, "the node's agent did not take the launch"
	}
	var nodes []string
	on := ""
	if id := servingNode(in); id != "" {
		nodes, on = []string{c.nodeName(id)}, " on "+c.nodeName(id)
	}
	c.record(history.TWorkerLaunchFailed, history.Warn, in.prof.Name,
		fmt.Sprintf("The serving launch of %s%s failed: %s (%s).", in.prof.Name, on, reason, msg),
		nodes, "", map[string]any{"reason": reason, "message": msg})
	c.keyLast(in)
}

// historyPlacement records the placement chosen for a new instance, with its
// key and the requests it is started for (history.TPlacementChosen).
func (c *schedCore) historyPlacement(in *inst, budgets []int, need int, measured bool) {
	ids := make([]string, len(in.placement.Nodes))
	for i, n := range in.placement.Nodes {
		ids[i] = string(n.ID)
	}
	data := map[string]any{"nodes": ids, "budgets_mib": budgets, "need_mib": need, "measured": measured}

	if in.script != nil { // script.go: what the profile script planned
		data["script_plan"] = planData(in.script.plan)
	}
	causeData(in, data)
	c.recordInst(in, history.TPlacementChosen, history.Info,
		fmt.Sprintf("Placement chosen for %s: %s.", in.prof.Name, joinNames(c.placementNames(in))), data)
}
