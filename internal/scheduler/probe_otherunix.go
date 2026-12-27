//go:build unix && !linux

package scheduler

import (
	"os/exec"
	"syscall"
)

// probeProcAttr makes the tool the leader of its own process group.
func probeProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
