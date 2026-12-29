//go:build unix

package scheduler

import (
	"os"
	"runtime"
	"syscall"
)

// peakKiB is the largest resident set of the probe's process, from its
// rusage (Linux: KiB; macOS and the BSDs other than Linux report bytes).
func peakKiB(ps *os.ProcessState) int64 {
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return int64(ru.Maxrss) / 1024
	}
	return int64(ru.Maxrss)
}
