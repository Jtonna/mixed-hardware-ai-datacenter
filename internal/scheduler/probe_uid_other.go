//go:build !linux

package scheduler

import "time"

// uidProc and the uid checks exist only on Linux, where the sandbox runs.
type uidProc struct{ start uint64 }

func (uidProc) String() string { return "" }

func sandboxUIDProcs(int) ([]uidProc, error) { return nil, nil }

func procStartTicks(int) (uint64, error) { return 0, nil }

func waitUIDGone(int, time.Duration) []uidProc { return nil }

func cleanUIDFiles(int, ...string) (int, error) { return 0, nil }

func sandboxUIDFree(ProbeSandbox) error { return nil }

func describeProcs([]uidProc) string { return "" }
