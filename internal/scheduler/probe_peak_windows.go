//go:build windows

package scheduler

import "os"

// peakKiB is not measured on Windows (probes run there only unsandboxed,
// for development).
func peakKiB(*os.ProcessState) int64 { return 0 }
