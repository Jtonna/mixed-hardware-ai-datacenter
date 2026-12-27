//go:build !linux

package enginestore

// exchange is not available here: the caller renames twice (merge.go).
func exchange(a, b string) (bool, error) { return false, nil }
