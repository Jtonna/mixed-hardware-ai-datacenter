//go:build linux

package scheduler

import (
	"os/exec"
	"syscall"
)

// probeProcAttr makes the tool the leader of its own process group, and has
// the kernel kill it if the scheduler dies first.
func probeProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
