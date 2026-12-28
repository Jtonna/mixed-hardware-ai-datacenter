//go:build linux

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// How a role on the scheduler's machine is held on Linux: it starts through
// the probe helper's exec mode (probe_helper_linux.go), the scheduler binary
// re-executed with ProbeHelperArg, which sets the limits below and
// oom_score_adj 1000, drops to the roles' user (RunAs) with no
// supplementary groups and verifies the drop, sets the parent-death signal
// (SIGKILL) and no_new_privs, and execs the program in its platform folder
// with the role's whole environment. Without the probe's tight limits: a
// role is a server that holds a model.
//
// The parent-death signal fires when the thread that started the helper
// ends; the Go runtime ends a thread only when a goroutine locked to it
// returns still locked, which no scheduler code does (startLocked unlocks
// after Wait), so in practice it fires when the scheduler process ends.
const (
	localProcesses  = 4096    // RLIMIT_NPROC: processes and threads of the roles' uid, all roles together
	localOpenFiles  = 65536   // RLIMIT_NOFILE
	localStackMiB   = 8       // RLIMIT_STACK (glibc's default thread stack)
	localUnlimited  = 1 << 50 // RLIMIT_DATA and RLIMIT_FSIZE: no cap of our own (the container's mem_limit is the bound)
	localReapWait   = 5 * time.Second
	localHelperWait = 10 * time.Second
)

// localLimits are a role's limits: core dumps, mlock and POSIX message
// queues off (0), as for a probe tool.
func (l *LocalLaunch) localLimits() probeLimits {
	lim := probeLimits{Data: localUnlimited, FSize: localUnlimited, NoFile: localOpenFiles, Stack: localStackMiB << 20}
	if l.RunAs != nil {
		lim.NProc = localProcesses
	}
	return lim
}

// helperArgv is the helper's command line (nil Helper: /proc/self/exe
// ProbeHelperArg, the scheduler binary itself).
func (l *LocalLaunch) helperArgv() []string {
	if len(l.Helper) > 0 {
		return l.Helper
	}
	return []string{"/proc/self/exe", ProbeHelperArg}
}

// helperSpec is the helper's spec for mode under the roles' user (-1 and
// -1 without RunAs: no drop, allowed only when the scheduler is not root).
func (l *LocalLaunch) helperSpec(mode string) probeHelperSpec {
	s := probeHelperSpec{V: 1, Mode: mode, Parent: os.Getpid(), UID: -1, GID: -1, Limits: l.localLimits()}
	if l.RunAs != nil {
		s.UID, s.GID = int(l.RunAs.UID), int(l.RunAs.GID)
	}
	return s
}

// wrap starts the role's argv through the helper, in dir (its platform
// folder), with env as its whole environment. The roles' user comes from
// the spec, so StartSpec.RunAs stays unset. nil (no helper) only for a
// scheduler running as root without RunAs, which cmd/llm-scheduler never
// configures (as root it always sets RunAs): the helper refuses to run a
// program as root.
func (l *LocalLaunch) wrap(dir string) func(argv, env []string) (instance.Wrapped, error) {
	if l.RunAs == nil && os.Geteuid() == 0 {
		return nil
	}
	return func(argv, env []string) (instance.Wrapped, error) {
		s := l.helperSpec("exec")
		s.Dir, s.Path, s.Args, s.Env = dir, argv[0], argv[1:], env
		b, err := json.Marshal(s)
		if err != nil {
			return instance.Wrapped{}, err
		}
		r, w, err := os.Pipe()
		if err != nil {
			return instance.Wrapped{}, err
		}
		return instance.Wrapped{Argv: l.helperArgv(), Env: []string{"LC_ALL=C"}, ExtraFiles: []*os.File{r},
			Started: func(ok bool) {
				r.Close()
				if !ok {
					w.Close()
					return
				}
				// a helper that dies early gets EPIPE here, harmlessly
				go supervise.Once("locallaunch.spec", func() { w.Write(b); w.Close() }, nil)
			}}, nil
	}
}

// startRunAs is the StartSpec.RunAs of a role: unset on Linux (the helper
// drops).
func (l *LocalLaunch) startRunAs() *instance.Credential { return nil }

// reapRoles kills every process of the roles' user (nothing without
// RunAs) and waits until none is left: at start, before the first role, and
// when the last running role has ended, so nothing a role left behind (a
// process that left its group) outlives it.
func (l *LocalLaunch) reapRoles() error {
	if l.RunAs == nil {
		return nil
	}
	uid := int(l.RunAs.UID)
	if left, err := sandboxUIDProcs(uid); err == nil && len(left) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), localHelperWait)
	defer cancel()
	sb := ProbeSandbox{Helper: l.helperArgv()}
	if _, err := sb.runHelper(ctx, l.helperSpec("reap"), nil); err != nil {
		return err
	}
	if left := waitUIDGone(uid, localReapWait); len(left) > 0 {
		return fmt.Errorf("processes of uid %d are left after the reap: %s", uid, describeProcs(left))
	}
	return nil
}
