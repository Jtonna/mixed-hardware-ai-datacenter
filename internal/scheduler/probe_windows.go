//go:build windows

package scheduler

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// probeProcAttr: Windows is a development platform; the tool gets its own
// process group and no window.
func probeProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
}

// killProbe kills the tool's process tree.
func killProbe(p *os.Process) {
	if p == nil {
		return
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if kill.Run() != nil {
		p.Kill()
	}
}

// reapProbeGroup does nothing on Windows: the tool's pid may already be
// reused, and Windows is a development platform only.
func reapProbeGroup(*os.Process) {}
