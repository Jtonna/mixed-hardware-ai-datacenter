package scheduler

import (
	"fmt"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Tight fit: a placement whose node holds what the load will take with the
// headroom kept starts, even when the node's margin does not fit on top: it
// starts as a tight fit. Only a placement short of that is refused or waits.
// With defaults.margin_refuses the margin must fit too.

// marginCounts: a placement short of its margin only is refused.
func (c *schedCore) marginCounts() bool { return c.cfg.Defaults.MarginRefuses }

// counted is margin when it counts, else 0.
func (c *schedCore) counted(margin int) int {
	if c.marginCounts() {
		return margin
	}
	return 0
}

// rowShort is how far row r falls short of what it must hold now: the load
// and, when it counts, the margin. 0 when it holds it.
func (c *schedCore) rowShort(r PlanMemoryNode) int {
	return max(r.WillTakeMiB+c.counted(r.MarginMiB)-r.AvailableMiB, 0)
}

// rowsShort is the node that falls shortest and by how much; "" when every
// row holds what it must.
func (c *schedCore) rowsShort(rows []PlanMemoryNode) (node string, by int) {
	for _, e := range rows {
		if s := c.rowShort(e); s > by {
			node, by = e.Node, s
		}
	}
	return node, by
}

// markTight sets Tight and MarginShortMiB on the rows that hold the load
// without the margin only, and returns them. None when tight fits are off.
func (c *schedCore) markTight(rows []PlanMemoryNode) (tight []PlanMemoryNode) {
	if c.marginCounts() {
		return nil
	}
	for i := range rows {
		r := &rows[i]
		if r.SpareMiB >= 0 && r.RemainsMiB < 0 {
			r.Tight, r.MarginShortMiB = true, -r.RemainsMiB
			tight = append(tight, *r)
		}
	}
	return tight
}

// tightText is the plan's and the log's words for a tight fit.
func tightText(tight []PlanMemoryNode) string {
	parts := make([]string, len(tight))
	for i, r := range tight {
		parts[i] = fmt.Sprintf("tight fit: %d MiB spare on %s, margin %d MiB not met", r.SpareMiB, r.Node, r.MarginMiB)
	}
	return strings.Join(parts, "; ")
}

// tightRows are the tight nodes of placement pl for p, as the gate sees
// them (p's own reservation freed).
func (c *schedCore) tightRows(p *core.Profile, pl core.Placement) []PlanMemoryNode {
	rows, ok := c.memoryRows(p, pl, map[string]bool{p.Name: true})
	if !ok {
		return nil
	}
	return c.markTight(rows)
}

// noteTight records a tight fit on a new instance and says so in the log.
func (c *schedCore) noteTight(in *inst) {
	c.fitting = in // as the gate saw it: its own reservation is not counted against it
	in.tight = c.tightRows(in.prof, in.placement)
	c.fitting = nil
	if len(in.tight) == 0 {
		return
	}
	for _, r := range in.tight {
		c.log.Warn("tight fit: loading with less than the margin spare", "profile", in.prof.Name, "instance_key", in.key, "node", r.Node,
			"will_take_mib", r.WillTakeMiB, "available_mib", r.AvailableMiB, "spare_mib", r.SpareMiB,
			"margin_mib", r.MarginMiB, "margin_short_mib", r.MarginShortMiB, "margin_rule", r.MarginRule)
	}
}

// tightHistory is the loadStarted event's tight_fit field.
func tightHistory(tight []PlanMemoryNode) []map[string]any {
	out := make([]map[string]any, len(tight))
	for i, r := range tight {
		out[i] = map[string]any{"id": string(r.ID), "node": r.Node, "will_take_mib": r.WillTakeMiB, "available_mib": r.AvailableMiB,
			"spare_mib": r.SpareMiB, "margin_mib": r.MarginMiB, "margin_short_mib": r.MarginShortMiB}
	}
	return out
}
