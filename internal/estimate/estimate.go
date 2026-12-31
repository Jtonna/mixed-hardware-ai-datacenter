package estimate

import "fmt"

// kvBytesRatio gives bytes per KV element as num/16 so that the
// fractional q8_0 (17/16) and q4_0 (9/16) sizes are exact.
var kvBytesRatio = map[string]uint64{
	"f16":  32,
	"q8_0": 17,
	"q4_0": 9,
}

// KVBytesPerElement returns bytes per KV cache element for a cache type.
func KVBytesPerElement(quant string) (float64, error) {
	n, ok := kvBytesRatio[quant]
	if !ok {
		return 0, fmt.Errorf("estimate: unknown KV cache type %q", quant)
	}
	return float64(n) / 16, nil
}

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
