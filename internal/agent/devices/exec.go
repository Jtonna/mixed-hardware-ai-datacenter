package devices

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// ExecWaitDelay is how long ExecRunner waits for the output pipe to reach
// its end once the program has exited, so a child of the program that keeps
// the pipe open cannot hold the read; after it the pipe is closed. It is
// also os/exec's WaitDelay: the time from the context's kill of the process
// group to os/exec's own kill of the process.
//
// Neither bounds the wait for a program that has not exited. A process in
// uninterruptible sleep (a driver call that does not return) does not die
// even from SIGKILL until the call returns; ExecAbandonGrace bounds that.
var ExecWaitDelay = 5 * time.Second

// ExecAbandonGrace is how long ExecRunner waits, after the context has
// ended and ExecWaitDelay has passed, for the killed program to exit. If it
// has not, the read is abandoned: ExecRunner returns ErrAbandoned, closes
// the output pipe, and leaves one goroutine that reaps the process whenever
// it does exit.
var ExecAbandonGrace = 5 * time.Second

// ErrAbandoned: the program was killed but did not exit, and the read
// stopped waiting for it. While it has not exited, no new read is started.
var ErrAbandoned = errors.New("device read abandoned: process did not exit")

// waitFn waits for the program; a variable so that a test can imitate a
// process that cannot be reaped.
var waitFn = (*exec.Cmd).Wait

// Test hooks (nil outside tests): testHookBeforeMark runs when the grace
// timer has fired, before the main path marks the process stuck;
// testHookBeforeSend runs in the reaper after its bookkeeping, before it
// hands the wait's result over.
var testHookBeforeMark, testHookBeforeSend func()

// stuck is the abandoned process that has not exited yet. There is at most
// one: no read starts while one is stuck. Its mutex also guards each read's
// reaped flag, so the main path marks a process only if the reaper has not
// reaped it, and a reaper that ends after the mark clears it.
var stuck struct {
	sync.Mutex
	pid  int
	path string
}

// Abandoned reports the abandoned process that has not exited yet.
func Abandoned() (pid int, path string, ok bool) {
	stuck.Lock()
	defer stuck.Unlock()
	return stuck.pid, stuck.path, stuck.pid != 0
}

// lockedBuffer is the combined output: written by the copy goroutine, read
// when ExecRunner returns (also when the copy has not ended).
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.b.Bytes()...)
}

// ExecRunner runs the program for real and returns its combined output.
//
// The program leads its own process group (on Unix), and when ctx ends the
// whole group is killed, so its children go with it. Once the program has
// exited, whatever is left of its group is killed too, and the output pipe
// is read to its end for at most ExecWaitDelay; a pipe still held after that
// (by a process outside the group) is closed and the error says so.
//
// A program that does not exit even when killed is abandoned ExecWaitDelay
// + ExecAbandonGrace after ctx ended: the read returns ErrAbandoned with
// the output so far, its pipe is closed, and one goroutine waits to reap the
// process. Until that happens every call returns ErrAbandoned at once,
// without starting another copy.
func ExecRunner(ctx context.Context, path string, args, env []string) ([]byte, error) {
	if pid, p, ok := Abandoned(); ok {
		return nil, fmt.Errorf("%w: an earlier read of %s (pid %d) still has not exited; no new one is started", ErrAbandoned, p, pid)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), env...)
	ownGroup(cmd)
	cmd.WaitDelay = ExecWaitDelay
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	w.Close() // the program holds its own copy
	if err != nil {
		r.Close()
		return nil, err
	}
	var out lockedBuffer
	copied := make(chan struct{})
	go func() {
		io.Copy(&out, r)
		close(copied)
	}()
	pid := cmd.Process.Pid
	waited := make(chan error, 1)
	beforeMark, beforeSend := testHookBeforeMark, testHookBeforeSend
	reaped := false // under stuck's mutex
	// the reaper: also the one goroutine left after an abandon
	go func() {
		err := waitFn(cmd)
		killGroup(cmd)
		stuck.Lock()
		reaped = true
		if stuck.pid == pid {
			stuck.pid, stuck.path = 0, ""
		}
		stuck.Unlock()
		if beforeSend != nil {
			beforeSend()
		}
		waited <- err
	}()

	var werr error
	select {
	case werr = <-waited:
	case <-ctx.Done():
		grace := time.NewTimer(ExecWaitDelay + ExecAbandonGrace)
		select {
		case werr = <-waited:
			grace.Stop()
		case <-grace.C:
			if beforeMark != nil {
				beforeMark()
			}
			stuck.Lock()
			done := reaped
			if !done {
				stuck.pid, stuck.path = pid, path
			}
			stuck.Unlock()
			if done {
				// reaped between the timer and the mark: its result is on its way
				werr = <-waited
			} else {
				r.Close() // ends the copy goroutine; the pipe is not leaked
				<-copied
				return out.Bytes(), fmt.Errorf("%w (pid %d, still running %s after it was killed)", ErrAbandoned, pid, ExecWaitDelay+ExecAbandonGrace)
			}
		}
	}
	pipe := time.NewTimer(ExecWaitDelay)
	defer pipe.Stop()
	select {
	case <-copied:
	case <-pipe.C:
		r.Close()
		<-copied
		if werr == nil {
			werr = fmt.Errorf("the output pipe was still open %s after the program exited: %w", ExecWaitDelay, exec.ErrWaitDelay)
		}
	}
	r.Close()
	return out.Bytes(), werr
}
