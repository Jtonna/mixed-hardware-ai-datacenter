package scheduler

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// Memory safety on shared-memory nodes (GPU memory is system RAM there, so a
// load that exhausts the machine makes it unreachable for many minutes): a
// load is cancelled when a node it loads onto runs low on memory. Nothing
// here blocks: it reads the fleet view the step already holds.
// memoryFloorHit is the first shared-memory node of a loading instance whose
// fleet-reported available memory is below defaults.load_memory_floor_mib.
// The worker allocates its whole buffer in the first seconds of a load, so the
// available figure already includes the model: the rule is simply "available
// now < floor". It never acts on stale data (a view older than stale_after),
// on a node that is offline or absent, or on a figure the fleet did not report.
func (c *schedCore) memoryFloorHit(in *inst) (label string, avail int, hit bool) {
	floor := c.cfg.Defaults.LoadMemoryFloorMiB
	if floor <= 0 || !c.fresh {
		return "", 0, false
	}
	for _, pn := range in.placement.Nodes {
		n, ok := c.raw[pn.ID]
		if !ok || !n.SharedMemory || !n.Online || n.FreeUnknown {
			continue
		}
		if n.FreeMiB < floor {
			return nodeLabel(pn.ID, n), n.FreeMiB, true
		}
	}
	return "", 0, false
}

// memoryFigures is "node=available" for every shared-memory node of the
// instance, for the log.
func (c *schedCore) memoryFigures(in *inst) string {
	var parts []string
	for _, pn := range in.placement.Nodes {
		if n, ok := c.raw[pn.ID]; ok && n.SharedMemory {
			v := strconv.Itoa(n.FreeMiB)
			if n.FreeUnknown {
				v = "unknown"
			}
			parts = append(parts, nodeLabel(pn.ID, n)+"="+v)
		}
	}
	return strings.Join(parts, " ")
}

// cancelLowMemoryLoad fails a load whose node ran low on memory: the child is
// killed (not asked to stop), waiters get the same 502 as any load failure,
// the outcome is failed and the profile is backed off. The node is not
// quarantined: it did nothing wrong.
func (c *schedCore) cancelLowMemoryLoad(in *inst, label string, avail int) {
	floor := c.cfg.Defaults.LoadMemoryFloorMiB
	c.log.Error("load cancelled: a node ran low on memory", "profile", in.prof.Name, "instance_key", in.key, "node", label,
		"available_mib", avail, "floor_mib", floor, "node_memory_mib", c.memoryFigures(in),
		"elapsed", c.now.Sub(in.created).Round(1e6))
	c.recordInst(in, history.TLoadLowMemory, history.Error,
		fmt.Sprintf("Loading %s was cancelled: %s ran low on memory (%d MiB available, floor %d MiB).", in.prof.Name, label, avail, floor),
		map[string]any{"node": label, "available_mib": avail, "floor_mib": floor, "elapsed_s": secs(c.now.Sub(in.created))})
	c.hist[len(c.hist)-1].Nodes = []string{label}
	msg := fmt.Sprintf("load cancelled: %s ran low on memory during the load (available %d MiB, floor %d MiB)", label, avail, floor)
	c.failLoadMode(in, msg, nil, false, stopKill)
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
