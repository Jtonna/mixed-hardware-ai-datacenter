//go:build unix

package devices

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fdCount is the number of open file descriptors of this process.
func fdCount(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	return len(ents)
}

// A llama-server that cannot die (uninterruptible sleep in a driver call):
// the kill is sent, but the process is not reaped. A test cannot put a
// process in D state, so the stand-in is a sleep whose wait does not return
// until the test lets it (waitFn), the nearest it can come. The read must
// return after its deadline anyway, say the process was abandoned, start no
// second copy while it is stuck, and leave no descriptor open; once the
// process is reaped, the next read works.
func TestExecRunnerAbandonsAProcessThatCannotDie(t *testing.T) {
	oldWait, oldDelay, oldGrace := waitFn, ExecWaitDelay, ExecAbandonGrace
	release := make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	waitFn = func(c *exec.Cmd) error { <-release; return c.Wait() } // not reaped until let go
	ExecWaitDelay, ExecAbandonGrace = 200*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { letGo(); waitFn, ExecWaitDelay, ExecAbandonGrace = oldWait, oldDelay, oldGrace })

	dir := t.TempDir()
	prog := filepath.Join(dir, "llama-server")
	pidFile := filepath.Join(dir, "pid")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho $$ > "+pidFile+"\necho Available devices:\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	killPidFileOnCleanup(t, pidFile)
	before := fdCount(t)

	// 1 s: the deadline must cover sh's start and its echo before the group
	// kill, also at --cpus 2
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan runResult, 1)
	began := time.Now()
	go func() {
		out, err := ExecRunner(ctx, prog, []string{"--list-devices"}, nil)
		done <- runResult{out, err}
	}()
	var r runResult
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ExecRunner still waiting 10 s after its 1s deadline on a process that cannot die")
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("returned after %s, want about deadline + wait delay + grace (1.5s)", took)
	}
	if !errors.Is(r.err, ErrAbandoned) || !strings.Contains(r.err.Error(), "device read abandoned: process did not exit") {
		t.Fatalf("err %v, want ErrAbandoned", r.err)
	}
	if !strings.Contains(string(r.out), "Available devices:") {
		t.Errorf("the output read so far is lost: %q", r.out)
	}
	pid := readPid(t, pidFile)
	if got, _, ok := Abandoned(); !ok || got != pid {
		t.Errorf("Abandoned() = %d, %v; want pid %d", got, ok, pid)
	}

	// While it is stuck, no second copy is started.
	marker := filepath.Join(dir, "second-start")
	os.WriteFile(prog, []byte("#!/bin/sh\ntouch "+marker+"\necho Available devices:\n"), 0o755)
	_, err := ExecRunner(context.Background(), prog, []string{"--list-devices"}, nil)
	if !errors.Is(err, ErrAbandoned) || !strings.Contains(err.Error(), "still has not exited") {
		t.Errorf("second read while stuck: err %v, want ErrAbandoned naming the stuck process", err)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Error("a second llama-server was started while the first is stuck")
	}

	// The abandoned read leaves its pipe closed. What stays open is the stuck
	// process's own handle (os/exec's pidfd on Linux), at most one
	// descriptor, until the process is reaped.
	if after := fdCount(t); after > before+1 {
		t.Errorf("open descriptors %d after the abandoned read, %d before: more than the stuck process's handle", after, before)
	}

	// The stuck process is reaped at last: the abandonment is cleared and reads work again.
	syscall.Kill(pid, syscall.SIGKILL)
	letGo()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, ok := Abandoned(); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still marked abandoned 5 s after the process was killed for real")
		}
		time.Sleep(20 * time.Millisecond)
	}
	out, err := ExecRunner(context.Background(), prog, []string{"--list-devices"}, nil)
	if err != nil || !strings.Contains(string(out), "Available devices:") {
		t.Errorf("read after the stuck one ended: %q, %v", out, err)
	}
	if after := fdCount(t); after > before {
		t.Errorf("open descriptors %d once the stuck process was reaped, %d before", after, before)
	}
}

// S-1: the process is reaped right at the grace deadline (a driver call with
// a timeout of about deadline + wait delay + grace). The reaper has done its
// bookkeeping but not yet handed its result over when the main path marks
// the process stuck. The mark must still end cleared: before the fix the
// main path took its default branch, marked a process that was already
// reaped, and every later read returned ErrAbandoned until the agent restarted.
func TestExecRunnerReapAtTheGraceDeadlineLeavesNoMark(t *testing.T) {
	oldWait, oldDelay, oldGrace := waitFn, ExecWaitDelay, ExecAbandonGrace
	release, reaped, mainDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once, doneOnce sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	endMain := func() { doneOnce.Do(func() { close(mainDone) }) }
	waitFn = func(c *exec.Cmd) error { <-release; return c.Wait() }
	ExecWaitDelay, ExecAbandonGrace = 200*time.Millisecond, 300*time.Millisecond
	testHookBeforeMark = func() { letGo(); <-reaped } // the process exits right now
	testHookBeforeSend = func() {
		close(reaped)
		select { // hold the hand-over until the main path has decided (bounded)
		case <-mainDone:
		case <-time.After(2 * time.Second):
		}
	}
	t.Cleanup(func() {
		letGo()
		endMain()
		waitFn, ExecWaitDelay, ExecAbandonGrace = oldWait, oldDelay, oldGrace
		testHookBeforeMark, testHookBeforeSend = nil, nil
		for i := 0; i < 250; i++ { // leave no mark for the next test
			if _, _, ok := Abandoned(); !ok {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		stuck.Lock()
		stuck.pid, stuck.path = 0, ""
		stuck.Unlock()
	})

	dir := t.TempDir()
	prog := filepath.Join(dir, "llama-server")
	pidFile := filepath.Join(dir, "pid")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho $$ > "+pidFile+"\necho Available devices:\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	killPidFileOnCleanup(t, pidFile)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := ExecRunner(ctx, prog, []string{"--list-devices"}, nil)
	endMain()
	if errors.Is(err, ErrAbandoned) {
		t.Errorf("err %v: the process was reaped at the deadline, the read must not be abandoned", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, ok := Abandoned(); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stuck mark names a process that was already reaped, 3 s after the read: every later read is refused")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
