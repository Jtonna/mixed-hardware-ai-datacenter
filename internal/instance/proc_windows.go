//go:build windows

package instance

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// prepare gives the child its own process group so console Ctrl-C aimed at
// the scheduler does not reach it. Windows is a development platform only.
func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// runAs is refused: Windows children run as the scheduler's user.
func runAs(*exec.Cmd, Credential) error {
	return errors.New("running a child as another user is not supported on Windows")
}

// terminate kills the child's process tree at once; Windows has no SIGTERM
// equivalent for console children, so graceful is ignored.
func terminate(p *os.Process, graceful bool) {
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := kill.Run(); err != nil {
		p.Kill()
	}
}

// exitSignal is always "" on Windows.
func exitSignal(ps *os.ProcessState) string { return "" }
