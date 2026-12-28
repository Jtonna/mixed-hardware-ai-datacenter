package devices

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// ExecWaitDelay is how long ExecRunner waits for the output pipe to close
// once the program has exited or been killed. A child of the program that
// keeps the pipe open (or a program that cannot be killed) must not hold the
// device read, and so programs_ready, for ever.
var ExecWaitDelay = 5 * time.Second

// ExecRunner runs the program for real and returns its combined output.
//
// The program leads its own process group (on Unix), and when ctx ends the
// whole group is killed, so its children go with it. If the output pipe is
// still open ExecWaitDelay after that, the wait gives up and the error
// says so (exec.ErrWaitDelay, or the kill's error).
func ExecRunner(ctx context.Context, path string, args, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), env...)
	ownGroup(cmd)
	cmd.WaitDelay = ExecWaitDelay
	return cmd.CombinedOutput()
}
