//go:build unix

package scheduler

import (
	"os"
	"syscall"
)

// killProbe kills a probe's whole process group (probeProcAttr made the tool
// its leader), so nothing it started outlives it. A group already gone is fine.
func killProbe(p *os.Process) {
	if p == nil {
		return
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil {
		p.Kill()
	}
}

// reapProbeGroup kills what a finished tool left running in its process
// group. The kernel keeps a group's id while any member lives, so with
// leftovers this reaches only them; with none the call finds no group (a
// new group taking that very id in the same instant is the one, negligible,
// exception).
func reapProbeGroup(p *os.Process) {
	if p != nil {
		syscall.Kill(-p.Pid, syscall.SIGKILL)
	}
}
