//go:build !windows

package devices

import (
	"os/exec"
	"syscall"
)

// ownGroup puts the program in a process group of its own and makes the
// context's cancel kill that whole group, children included.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// killGroup kills what is left of the program's group once it has been
// waited for. Linux does not hand out a pid that is still in use as a
// process group id, so -pid can only name this group (or nothing: ESRCH).
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil && cmd.ProcessState != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
