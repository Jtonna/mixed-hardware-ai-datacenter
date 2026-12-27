package scheduler

import (
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// splitFractionsOf is every placement node's share of p's model on pl, in
// placement order, as p's engine splits it (engine.SplitFractions).
func splitFractionsOf(p core.Profile, pl core.Placement) []float64 {
	return engine.SplitFractions(engine.For(p), p, pl)
}
