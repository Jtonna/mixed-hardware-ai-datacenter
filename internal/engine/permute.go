package engine

// Permute returns v in the order order gives (v[order[0]], v[order[1]],
// ...); v is returned unchanged when the lengths differ.
func Permute[T any](v []T, order []int) []T {
	if len(v) != len(order) {
		return v
	}
	out := make([]T, len(v))
	for i, j := range order {
		out[i] = v[j]
	}
	return out
}

// Unpermute undoes Permute: given w = Permute(v, order) it returns v
// (out[order[i]] = w[i]); w is returned unchanged when the lengths differ
// or order is not a permutation.
func Unpermute[T any](w []T, order []int) []T {
	if len(w) != len(order) {
		return w
	}
	out := make([]T, len(w))
	seen := make([]bool, len(w))
	for i, j := range order {
		if j < 0 || j >= len(w) || seen[j] {
			return w
		}
		seen[j] = true
		out[j] = w[i]
	}
	return out
}
