//go:build unix

package devices

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type runResult struct {
	out []byte
	err error
}

// runBounded runs ExecRunner in the background and fails the test when it
// has not returned within limit: on a hang the test says so instead of
// waiting for the child's 300 s sleep.
func runBounded(t *testing.T, timeout, limit time.Duration, script string) runResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	done := make(chan runResult, 1)
	go func() {
		out, err := ExecRunner(ctx, "/bin/sh", []string{"-c", script}, nil)
		done <- runResult{out, err}
	}()
	select {
	case r := <-done:
		return r
	case <-time.After(limit):
		t.Fatalf("ExecRunner had not returned %s after its %s timeout: a child holding the output pipe holds the device read (and programs_ready) for ever", limit, timeout)
		return runResult{}
	}
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && perr == nil && pid > 0 {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pid in %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// killPidFileOnCleanup kills the child named in path when the test ends,
// also when the runner hung and the test failed before its own check.
func killPidFileOnCleanup(t *testing.T, path string) {
	t.Cleanup(func() {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

// gone: the process no longer exists, or is a zombie waiting to be reaped.
func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i > 0 && i+2 < len(s) && s[i+2] == 'Z'
}

// A llama-server whose --list-devices leaves a child holding stdout: when
// the read's timeout kills it, the child is killed with it (same process
// group) and the runner returns at once.
func TestExecRunnerKillsTheChildrenAtTheTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "sleep 300 & echo $! > " + pidFile + "; echo started; wait"
	killPidFileOnCleanup(t, pidFile)
	began := time.Now()
	r := runBounded(t, 300*time.Millisecond, 10*time.Second, script)
	if r.err == nil {
		t.Fatalf("no error after the timeout; output %q", r.out)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("returned after %s, want soon after the 300ms timeout", took)
	}
	if !strings.Contains(string(r.out), "started") {
		t.Errorf("output %q lost", r.out)
	}
	pid := readPid(t, pidFile)
	deadline := time.Now().Add(3 * time.Second)
	for !gone(pid) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the child %d outlived the killed program", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The program exits by itself and leaves a child holding stdout (a stand-in
// llama-server did exactly that in the 28 Dec reproduction): the runner gives
// up on the pipe ExecWaitDelay after the exit, and the child is killed.
func TestExecRunnerReturnsWhenAnExitedProgramLeftAChild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "sleep 300 & echo $! > " + pidFile + "; echo started; exit 2"
	killPidFileOnCleanup(t, pidFile)
	began := time.Now()
	r := runBounded(t, 60*time.Second, 20*time.Second, script)
	if r.err == nil || !strings.Contains(string(r.out), "started") {
		t.Fatalf("err %v, output %q", r.err, r.out)
	}
	if took := time.Since(began); took > 12*time.Second {
		t.Errorf("returned after %s, want about the wait delay", took)
	}
	pid := readPid(t, pidFile)
	deadline := time.Now().Add(3 * time.Second)
	for !gone(pid) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the child %d of the exited program is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A child that left the program's process group (its own session) and holds
// stdout cannot be killed with the group; the runner still gives up on the
// pipe ExecWaitDelay after the kill.
func TestExecRunnerGivesUpOnAPipeHeldOutsideTheGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "setsid sh -c 'echo $$ > " + pidFile + "; exec sleep 300' & echo started; wait"
	killPidFileOnCleanup(t, pidFile)
	began := time.Now()
	r := runBounded(t, 300*time.Millisecond, 20*time.Second, script)
	if r.err == nil {
		t.Fatalf("no error; output %q", r.out)
	}
	if took := time.Since(began); took > 12*time.Second {
		t.Errorf("returned after %s, want about the timeout plus the wait delay", took)
	}
}
