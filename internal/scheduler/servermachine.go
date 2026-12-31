package scheduler

import (
	"slices"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// serverName is the scheduler's machine as plans name it: its local node
// (the lowest id when there are several, so the name never moves between
// two reads), else "the scheduler's machine".
func (c *schedCore) serverName() string {
	var ids []core.NodeID
	for id, n := range c.raw {
		if n.Local {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "the scheduler's machine"
	}
	slices.Sort(ids)
	return c.nodeName(ids[0])
}

// localNode is the scheduler's own node, when the view has one.
func (c *schedCore) localNode() (core.NodeID, bool) {
	for id, n := range c.raw {
		if n.Local {
			return id, true
		}
	}
	return "", false
}

// serverOff: the scheduler's machine is switched off: its node is excluded
// by config (exclude_nodes) or paused by an operator. No role of a script is
// started on it then. Other unplaced reasons (host_machine: the scheduler's
// own agent is never a worker) and a short agent hold are not "switched off".
func (c *schedCore) serverOff() bool {
	if !c.agents {
		return false
	}
	id, ok := c.localNode()
	if !ok {
		return false
	}
	return c.excluded(c.raw[id]) || c.unplaced[id] == UnplacedPaused
}
