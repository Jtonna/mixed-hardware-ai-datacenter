//go:build !linux

package scheduler

import (
	"fmt"
	"os"
)

// ProbeHelperMain: the probe sandbox helper exists only on Linux.
func ProbeHelperMain() int {
	fmt.Fprintln(os.Stderr, "probe sandbox: the helper runs only on Linux")
	return probeHelperExit
}
