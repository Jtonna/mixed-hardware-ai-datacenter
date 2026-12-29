//go:build linux

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A process of the sandbox uid that is not a probe's makes the sandbox
// refuse every tool: no helper starts while it runs. The answer does not
// name it (a client reads it); the log does, once.
func TestHelpers_NoStartWhileAStrangerHasTheSandboxUID(t *testing.T) {
	requireRoot(t)
	logs := blockedWindow(t, "a process that is not a probe runs as the probe sandbox's user", func(t *testing.T) func() {
		c := exec.Command("/bin/sleep", "600")
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{Uid: DefaultProbeUID, Gid: DefaultProbeGID}}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		stop := func() { c.Process.Kill(); c.Wait() }
		t.Cleanup(stop)
		return stop
	})
	got := logs.find("probe with helpers not started: the tool cannot run now")
	if len(got) != 1 {
		t.Fatalf("%d log lines, want 1", len(got))
	}
	if !strings.Contains(fmt.Sprint(got[0].Attrs["err"]), "/bin/sleep") {
		t.Fatalf("the log does not name the process: %v", got[0].Attrs)
	}
}

// A sandbox check that fails (a protected folder the tool could write to) is
// a fault of the installation: it is answered as an error, as a kept failed
// check is, and it is found before any helper starts, also the first time.
func TestHelpers_FirstFailedSandboxCheckStartsNoHelper(t *testing.T) {
	requireRoot(t)
	s, ph := asyncScheduler(t)
	if err := os.Chmod(mustPath(t, ph, "w.bin"), 0o666); err != nil {
		t.Fatal(err)
	}
	run := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	ctx, cancel := context.WithTimeout(withProbeScope(context.Background(), "src"), 30*time.Second)
	defer cancel()
	_, pending, err := run.ProbeAsync(ctx, helperReq("a"))
	if err == nil || !strings.Contains(err.Error(), "could write to") || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%q %v", pending, err)
	}
	if _, asked := takeWanted(t, s); asked {
		t.Fatal("helpers were asked for")
	}
}
