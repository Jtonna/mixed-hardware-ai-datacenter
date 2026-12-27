//go:build !linux

package scheduler

// uidProc and the uid checks exist only on Linux, where the sandbox runs.
type uidProc struct{}

func (uidProc) String() string { return "" }

func strangersOfUID(int, int) ([]uidProc, error) { return nil, nil }

func sandboxUIDFree(ProbeSandbox) error { return nil }

func describeProcs([]uidProc) string { return "" }
