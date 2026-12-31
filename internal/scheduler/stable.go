package scheduler

import (
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The stable placement order (placement_tolerance_mib; placer/stable.go).
//
// The figure a node is ordered by is its live budget held still: it is set
// to the live budget when first seen and moves to it again only when the live
// budget has moved by more than twice the tolerance, so readings that jitter
// by up to the tolerance either way never move it. It orders nodes and
// weights a split; it never decides a fit.

// trackSteady updates the held figures after the view is read.
func (c *schedCore) trackSteady() {
	tol := c.cfg.Defaults.PlacementToleranceMiB
	if tol <= 0 {
		clear(c.steady)
		return
	}
	for id := range c.steady {
		if _, ok := c.raw[id]; !ok {
			delete(c.steady, id)
		}
	}
	for id, n := range c.raw {
		live := c.liveBudget(id, n)
		if s, ok := c.steady[id]; !ok || live-s > 2*tol || s-live > 2*tol {
			c.steady[id] = live
		}
	}
}

// steadyOf is the node's held figure, or live when there is none.
func (c *schedCore) steadyOf(id core.NodeID, live int) int {
	if s, ok := c.steady[id]; ok && c.cfg.Defaults.PlacementToleranceMiB > 0 {
		return s
	}
	return live
}
