package scheduler

import (
	"errors"
	"fmt"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// fleet.wait(msg) is a not_now without a node (script wait.go). The queue answers
// it as scriptNotNow answers a named node in a state that passes by itself
// (its default case): the entry is held with the script's words,
// scriptTimeout (queue_timeout) answers it, and scriptPlan runs the script
// again every scriptReplan on newer facts. There is no node whose state to
// follow, so no early re-run, no refusal for a lasting state and no
// forced_node_grace: those belong to a named node (fleet.place's nodes=
// names one, and gets them). A plan check reports queue.

// scriptWaits: err is a fleet.wait(msg); why is the held text.
func scriptWaits(err error) (string, bool) {
	var se *script.Error
	if !errors.As(err, &se) || se.Kind != script.KindNotNow || se.Node != "" {
		return "", false
	}
	return "the script waits: " + se.Msg, true
}

// scriptWait is the queue's answer to a run that ended in fleet.wait(msg); false
// for any other result.
func (c *schedCore) scriptWait(e *entry, r *scriptRun) bool {
	why, ok := scriptWaits(r.err)
	if !ok {
		return false
	}
	c.noteHeld(e, heldNoPlan, nil, heldPrefix+why)
	for _, name := range e.evicted { // fleet.place's words name no node
		if in := c.insts[name]; in != nil {
			for _, pn := range in.placement.Nodes {
				if n, ok := c.node(pn.ID); ok {
					why += fmt.Sprintf("; node %s is held by %s, which was already evicted once for this request and is not evicted again: %d MiB free",
						c.nodeName(pn.ID), name, max(c.liveBudget(pn.ID, n), 0))
				}
			}
		}
	}
	c.scriptTimeout(e, why)
	return true
}
