package scheduler

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// stranger is a process of the roles' uid that this scheduler never
// started (another program's, where that uid is someone else's): a sleep
// left by a shell that exits, so the container's init reaps it.
func stranger(t *testing.T) int {
	t.Helper()
	c := exec.Command("/bin/sh", "-c", "/usr/bin/setsid /usr/bin/sleep 600 </dev/null >/dev/null 2>&1 & echo $!")
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: testRunAs.UID, Gid: testRunAs.GID, Groups: []uint32{}}}
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// strangerAlive: pid still runs (a zombie counts as gone).
func strangerAlive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err == nil && !strings.Contains(string(b), ") Z ")
}

// Review S3: nothing is ever killed by uid unless local launches are on here
// (Prepare passed, with an allowlist) AND the scheduler runs in a PID
// namespace of its own. Every combination, with a process of the roles'
// uid that this scheduler did not start.
func TestLocalLaunch_ReapOnlyWhenOnAndInOwnPIDNamespace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	defer func(f func() (bool, error)) { ownPIDNamespace = f }(ownPIDNamespace)
	newOff := func() *LocalLaunch { // launches off: Prepare never ran (an empty allowlist)
		return &LocalLaunch{RunAs: testRunAs, KeyDir: filepath.Join(t.TempDir(), "keys"), Launcher: &instance.ProcessLauncher{}}
	}
	for _, own := range []bool{true, false} {
		ownPIDNamespace = func() (bool, error) {
			if own {
				return true, nil
			}
			return false, errors.New("its PID namespace is the host's, " + hostPIDNamespace)
		}
		// off: neither the exit nor anything else kills by uid
		s := stranger(t)
		l := newOff()
		if err := l.Shutdown(); err != nil || !strangerAlive(s) {
			t.Fatalf("off, own namespace %v: Shutdown %v, the stranger alive %v", own, err, strangerAlive(s))
		}
		// on: Prepare's reap clears the uid only in a namespace of its own
		l = newOff()
		err := l.Prepare()
		time.Sleep(50 * time.Millisecond)
		if own {
			if err != nil || strangerAlive(s) {
				t.Fatalf("on, own namespace: Prepare %v, the leftover alive %v", err, strangerAlive(s))
			}
			continue
		}
		if !errors.Is(err, ErrNoOwnPIDNamespace) || !strangerAlive(s) {
			t.Fatalf("on, host namespace: Prepare %v, the stranger alive %v", err, strangerAlive(s))
		}
		if err := l.Shutdown(); err != nil || !strangerAlive(s) {
			t.Fatalf("on, host namespace: Shutdown %v, the stranger alive %v", err, strangerAlive(s))
		}
	}
}

// The real check: the test container has a PID namespace of its own.
func TestOwnPIDNamespace_InAContainer(t *testing.T) {
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Skip("not in a container")
	}
	if own, err := ownPIDNamespace(); !own {
		t.Fatalf("in a container: own %v %v", own, err)
	}
}
