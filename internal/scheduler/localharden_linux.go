//go:build linux

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
	"golang.org/x/sys/unix"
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
// scheduler running as root without RunAs, which StartGeneric refuses
// outside this package's tests (cmd/llm-scheduler always sets RunAs as
// root).
func (l *LocalLaunch) wrap(dir string) func(argv, env []string) (instance.Wrapped, error) {
	if l.RunAs == nil && os.Geteuid() == 0 {
		return nil
	}
	return func(argv, env []string) (instance.Wrapped, error) {
		s := l.helperSpec("exec")
		s.Dir, s.Path, s.Args, s.Env = dir, argv[0], argv[1:], env
		s.Nice, s.CPUs = localNice, localCPUs()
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
	if l.RunAs == nil || !l.prepared { // launches never on here: the uid is not ours to clear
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

// hostPIDNamespace is the link text of the kernel's initial PID namespace
// (PROC_PID_INIT_INO).
const hostPIDNamespace = "pid:[4026531836]"

// ownPIDNamespace says whether this process runs in a PID namespace of
// its own (pidNamespaceOwn on procRoot); a test sets another.
var ownPIDNamespace = func() (bool, error) { return pidNamespaceOwn(procRoot) }

// procRoot is the procfs mount ownPIDNamespace reads (a test sets a fake).
var procRoot = "/proc"

// pidNamespaceOwn reads the process tree under proc (a procfs mount). The
// namespace is the scheduler's own (its container's) only when all three
// hold; anything that cannot be read counts as not:
//   - it is not the kernel's initial PID namespace;
//   - PID 1 of it is in the scheduler's cgroup: /proc/1/cgroup and
//     /proc/self/cgroup have the same whole content, every line (cgroup v1
//     has one per controller hierarchy; one differing controller is
//     enough to tell another cgroup). A container's processes all share
//     its cgroup, so its init does. The init of a host, of a VM under a
//     nested host (--pid=host there gives a non-initial namespace) or of
//     another container (pid: service:<other>) is in another cgroup; in a
//     private cgroup namespace it reads as a path above the root ("/.."),
//     so equal texts mean the same cgroup there too;
//   - the scheduler is PID 1 or descends from it (its parent chain reaches
//     1): a process entered into the namespace from outside (setns, an
//     exec into a container) has parent 0.
//
// Not detected: another container that joins the scheduler's namespace
// (pid: service:<scheduler>); its processes are not under PID 1's cgroup
// but nothing here lists them.
func pidNamespaceOwn(proc string) (bool, error) {
	ns, err := os.Readlink(proc + "/self/ns/pid")
	if err != nil {
		return false, err
	}
	if ns == hostPIDNamespace {
		return false, errors.New("its PID namespace is the host's, " + ns)
	}
	self, err := os.ReadFile(proc + "/self/cgroup")
	if err != nil {
		return false, fmt.Errorf("its own cgroup cannot be read: %v", err)
	}
	pid1, err := os.ReadFile(proc + "/1/cgroup")
	if err != nil {
		return false, fmt.Errorf("the cgroup of PID 1 cannot be read: %v", err)
	}
	if string(self) != string(pid1) {
		return false, fmt.Errorf("PID 1 of its PID namespace (%s) is in another cgroup, so the namespace is shared with another container or a host", ns)
	}
	pid, ppid, err := procParent(proc + "/self/stat")
	for steps := 0; err == nil && pid != 1; steps++ {
		switch {
		case ppid == 0:
			return false, fmt.Errorf("it does not descend from PID 1 of its PID namespace (%s): it was entered from outside", ns)
		case steps >= 256:
			return false, fmt.Errorf("its parent chain does not reach PID 1 of its PID namespace (%s)", ns)
		}
		pid, ppid, err = procParent(proc + "/" + strconv.Itoa(ppid) + "/stat")
	}
	if err != nil {
		return false, fmt.Errorf("its parent chain cannot be read: %v", err)
	}
	return true, nil
}

// procParent reads the pid and the parent pid of a /proc/<pid>/stat file;
// the command name between the parentheses may hold anything, so the
// fields are read after its last ')'.
func procParent(path string) (pid, ppid int, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	s := string(b)
	open, end := strings.IndexByte(s, ' '), strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return 0, 0, fmt.Errorf("%s: no command name", path)
	}
	f := strings.Fields(s[end+1:])
	if len(f) < 2 {
		return 0, 0, fmt.Errorf("%s: no parent", path)
	}
	if pid, err = strconv.Atoi(s[:open]); err == nil {
		ppid, err = strconv.Atoi(f[1])
	}
	return pid, ppid, err
}

// A role's CPU (hardening S3). Nothing here caps a role's total CPU: a
// per-role cpu.max needs a writable cgroup (a privileged container or
// CAP_SYS_ADMIN, which Potluck does not ask for), and the only real bound
// would be a cpus: limit on the service, which bounds the scheduler and
// its roles together. What a role is given:
//   - nice localNice, with RLIMIT_NICE 0, so it cannot lower it (no
//     CAP_SYS_NICE). Nice weighs threads: one busy role thread against a
//     scheduler thread leaves the scheduler about 90 % of a CPU (CFS
//     weights 1024 and 110), 32 busy role threads about 22 %. It bounds
//     nothing on an idle machine.
//   - the scheduler's CPUs less the first (localCPUs), a default the role
//     can undo (sched_setaffinity on itself needs no privilege).
//   - no RLIMIT_CPU: it counts CPU seconds over a process's whole life, so
//     it kills a long-running server however lightly it works; a value
//     that never fires for a server bounds nothing.
//
// The container's own CPU quota (compose cpus, if set) bounds the
// scheduler and its roles together, as before.
const localNice = 10

// localCPUs is the CPUs a role may run on: the scheduler's less the
// lowest, or nil (no mask) when the scheduler has only one.
func localCPUs() []int {
	c := schedCPUs()
	if len(c) < 2 {
		return nil
	}
	return c[1:]
}

// schedCPUs is the CPUs the scheduler may run on, ascending.
func schedCPUs() []int {
	var set unix.CPUSet
	if unix.SchedGetaffinity(0, &set) != nil {
		return nil
	}
	var out []int
	for c := 0; c < len(set)*64; c++ {
		if set.IsSet(c) {
			out = append(out, c)
		}
	}
	return out
}

// cpuList is cpus in the kernel's list form (Cpus_allowed_list: "1-3,5").
func cpuList(cpus []int) string {
	var b strings.Builder
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(cpus[i]))
		if j > i {
			b.WriteString("-" + strconv.Itoa(cpus[j]))
		}
		i = j + 1
	}
	return b.String()
}
