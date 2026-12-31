package scheduler

import (
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Running helper jobs (probehelpers.go): short launches on nodes, made for a
// question of a script, never for a load. A node of a running job is held by
// it (nodeState.projecting) and is not free.

// projPass is one running helper job.
type projPass struct {
	job     uint64
	profile string
	trace   string // the key of the queue entry that asked (trace.go)
	nodes   []core.NodeID
	started time.Time
}

// effProject names a job's launches, for stopPass.
type effProject struct {
	job  uint64
	spec WorkerLaunchSpec
}

// WorkerStopWaiter is a WorkerLauncher that can stop a job's launches and
// wait for the agents to report them ended (pool.Pool.StopWait): the load
// that follows is sent to the same nodes at once, and an agent runs one
// launch at a time.
type WorkerStopWaiter interface {
	// StopWait stops every launch of iid (plain stop) and returns the nodes
	// whose launch was not confirmed ended.
	StopWait(iid uint64) []core.NodeID
}

// passStopHold is how long a node whose job launch was not confirmed
// stopped takes no new load: the lease of a launch (20 s, agent contract
// 6.2) is no longer renewed, so the agent ends it by then at the latest.
const passStopHold = 25 * time.Second

// passBusyWindow: within this long after a job ended on a node, a busy
// refusal of a launch there is the job's launch still stopping, not a
// failed load (agents.go workersLaunched).
const passBusyWindow = time.Minute

// nodeNames is ids by their names.
func (c *schedCore) nodeNames(ids []core.NodeID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = c.nodeName(id)
	}
	return out
}

// stopPass stops the job's launches and returns the nodes whose launch is
// not confirmed ended: with a launcher that cannot wait, every node.
func stopPass(w WorkerLauncher, ef effProject) []core.NodeID {
	if sw, ok := w.(WorkerStopWaiter); ok {
		return sw.StopWait(ef.job)
	}
	w.Stop(ef.job, nil)
	out := make([]core.NodeID, 0, len(ef.spec.Workers))
	for _, wt := range ef.spec.Workers {
		out = append(out, wt.Node)
	}
	return out
}

// afterPass: a helper job ended on node id less than passBusyWindow ago.
func (c *schedCore) afterPass(id core.NodeID) bool {
	ns := c.nodes[id]
	return ns != nil && !ns.passEnded.IsZero() && c.now.Sub(ns.passEnded) < passBusyWindow
}

// passReleased: the last release of node id was a helper job's.
func (c *schedCore) passReleased(id core.NodeID) bool {
	ns := c.nodes[id]
	return ns != nil && !ns.passEnded.IsZero() && ns.passEnded.Equal(ns.releasedAt)
}

// passSettling: node id was just released by a helper job and its figures
// are not yet known to be taken after the job's launch ended (the wait
// justReleased applies to a refusal: the stop seen and two readings since,
// or the free_average_window). The node takes no new load meanwhile
// (noNewLoad), so the load that follows the job starts from a settled free
// figure and its launches are not refused as busy.
func (c *schedCore) passSettling(id core.NodeID) bool {
	return c.passReleased(id) && c.nodes[id].expectStop && c.justReleased(id)
}
