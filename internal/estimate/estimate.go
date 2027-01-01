package estimate

// FitsMeasured reports whether Σ budget ≥ needsMiB (a measured need already
// includes overhead and compute buffers).
func FitsMeasured(budgetsMiB []int, needsMiB int) bool {
	var sum int64
	for _, b := range budgetsMiB {
		if b > 0 {
			sum += int64(b)
		}
	}
	return sum >= int64(needsMiB)
}
