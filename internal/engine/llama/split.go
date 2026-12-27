package llama

import "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"

// SplitFractions returns every placement node's share of the model, in
// placement order: its tensor split weight over the sum, exactly the split
// BuildArgs passes to the child (a placement's own split for an automatic
// placement, else the profile's, else the budgets). If the weights are
// unusable the model is assumed to be spread evenly. Nil for no nodes.
func SplitFractions(p core.Profile, pl core.Placement) []float64 {
	n := len(pl.Nodes)
	if n == 0 {
		return nil
	}
	w, err := splitWeights(p, pl)
	if err != nil {
		w = make([]int, n)
		for i := range w {
			w[i] = 1
		}
	}
	sum := 0
	for _, v := range w {
		sum += v
	}
	out := make([]float64, n)
	for i := range w {
		out[i] = float64(w[i]) / float64(sum)
	}
	return out
}
