//go:build linux

package scheduler

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ProbeHelperMain is the probe sandbox helper: the scheduler binary started
// by the scheduler itself with the single argument ProbeHelperArg
// (cmd/llm-scheduler/main.go dispatches to it before anything else). It
// reads its parameters (probeHelperSpec) from file descriptor 3, which must
// be a pipe, and refuses to run unless its parent is the scheduler that
// wrote them and it leads its own process group (Setpgid, as the scheduler
// starts it). Then it does only this, in this order: set the resource
// limits; drop privileges (setgroups, setgid, setuid) and verify the drop;
// set the parent-death signal again (the drop clears it) and no_new_privs;
// close fd 3; and, by mode, exec the tool in its working folder (exec),
// report which of the paths on stdin it could write to (check), or kill
// every process of the uid (reap). It opens no file for the tool: the tool
// is opened by execve, as the sandbox uid. The exit status is 125 when it
// refuses, with the reason on stderr.
func ProbeHelperMain() int {
	// no_new_privs, the parent-death signal and execve act on the calling
	// thread: keep everything on one.
	runtime.LockOSThread()
	if err := probeHelper(); err != nil {
		fmt.Fprintf(os.Stderr, "probe sandbox: %v\n", err)
		return probeHelperExit
	}
	return 0
}

func probeHelper() error {
	if len(os.Args) != 2 || os.Args[1] != ProbeHelperArg {
		return errors.New("takes exactly one argument")
	}
	spec, err := readHelperSpec()
	if err != nil {
		return err
	}
	if err := spec.validate(); err != nil {
		return err
	}
	if os.Getppid() != spec.Parent {
		return fmt.Errorf("started by pid %d, not by the scheduler (pid %d)", os.Getppid(), spec.Parent)
	}
	if pg := syscall.Getpgrp(); pg != os.Getpid() {
		return errors.New("not the leader of its own process group")
	}
	drop := spec.UID >= 0
	root := os.Geteuid() == 0
	switch {
	case root && !drop:
		return errors.New("runs as root and was not told a uid to drop to: refused")
	case !root && drop:
		return fmt.Errorf("is not root (euid %d), so it cannot switch to uid %d", os.Geteuid(), spec.UID)
	}
	if err := setHelperLimits(spec.Limits); err != nil {
		return err
	}
	// The OOM killer should pick the tool before the scheduler: the memory
	// cap is per process, so the container's limit is the real bound. The
	// value is kept across the drop, exec and fork. The container has no
	// CAP_SYS_RESOURCE, so this write does not raise the floor
	// (oom_score_adj_min): the tool may lower its own score back down to the
	// scheduler's (0 in a default container, TestProbeSandbox_OOMFloor),
	// never below it. A tool that does so competes with the scheduler on
	// memory size alone.
	if err := setOOMScoreAdj(1000); err != nil {
		return err
	}
	if err := setHelperCPU(spec.Nice, spec.CPUs); err != nil {
		return err
	}
	if drop {
		if err := dropPrivileges(spec.UID, spec.GID); err != nil {
			return err
		}
	}
	// commit_creds clears the parent-death signal on a uid change: set it
	// again, then make sure the scheduler did not die before it was set.
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0); err != nil {
		return fmt.Errorf("parent-death signal: %v", err)
	}
	if os.Getppid() != spec.Parent {
		return errors.New("the scheduler is gone")
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %v", err)
	}
	unix.Close(3)
	switch spec.Mode {
	case "check":
		return helperCheck()
	case "reap":
		// as the sandbox uid, -1 reaches exactly the processes of that uid
		// (and not this one)
		if err := unix.Kill(-1, unix.SIGKILL); err != nil && err != unix.ESRCH {
			return fmt.Errorf("kill: %v", err)
		}
		return nil
	}
	if err := unix.Chdir(spec.Dir); err != nil {
		return fmt.Errorf("working folder: %v", err)
	}
	argv := append([]string{spec.Path}, spec.Args...)
	err = unix.Exec(spec.Path, argv, spec.Env)
	return fmt.Errorf("exec %s: %v", spec.Path, err)
}

// setHelperCPU sets this thread's nice value (kept across the drop and
// exec, inherited by every thread and child) with RLIMIT_NICE 0, so that
// after the drop it can only be raised, and its CPU set. Nothing for 0 and
// an empty set.
func setHelperCPU(nice int, cpus []int) error {
	if nice > 0 {
		if err := unix.Setrlimit(unix.RLIMIT_NICE, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
			return fmt.Errorf("RLIMIT_NICE: %v", err)
		}
		if err := unix.Setpriority(unix.PRIO_PROCESS, 0, nice); err != nil {
			return fmt.Errorf("nice: %v", err)
		}
	}
	if len(cpus) > 0 {
		var set unix.CPUSet
		for _, c := range cpus {
			set.Set(c)
		}
		if err := unix.SchedSetaffinity(0, &set); err != nil {
			return fmt.Errorf("CPU set %v: %v", cpus, err)
		}
	}
	return nil
}

// setOOMScoreAdj writes this process's oom_score_adj (its own /proc file:
// nothing is opened for the tool).
func setOOMScoreAdj(v int) error {
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte(fmt.Sprint(v)), 0); err != nil {
		return fmt.Errorf("oom_score_adj: %v", err)
	}
	return nil
}

// readHelperSpec reads the spec from fd 3, which must be a pipe.
func readHelperSpec() (probeHelperSpec, error) {
	var spec probeHelperSpec
	var st unix.Stat_t
	if err := unix.Fstat(3, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return spec, errors.New("file descriptor 3 is not a pipe from the scheduler")
	}
	f := os.NewFile(3, "spec")
	b, err := io.ReadAll(io.LimitReader(f, 4<<20+1))
	if err != nil {
		return spec, fmt.Errorf("read spec: %v", err)
	}
	if len(b) > 4<<20 {
		return spec, errors.New("spec too long")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return spec, fmt.Errorf("spec: %v", err)
	}
	if dec.More() {
		return spec, errors.New("spec: trailing data")
	}
	return spec, nil
}

// validate checks the spec's fixed form.
func (s probeHelperSpec) validate() error {
	if s.V != 1 {
		return fmt.Errorf("spec version %d", s.V)
	}
	switch {
	case s.UID == -1 && s.GID == -1:
	case s.UID > 0 && s.GID > 0 && s.UID < 1<<31 && s.GID < 1<<31:
	default:
		return fmt.Errorf("uid %d gid %d: both above 0, or both -1", s.UID, s.GID)
	}
	l := s.Limits
	const most = 1 << 50
	for _, v := range []uint64{l.Data, l.FSize, l.NoFile, l.Stack} {
		if v == 0 || v > most {
			return errors.New("limits out of range")
		}
	}
	// nproc 0 (left as it is) only without a uid drop
	if l.NProc > most || (l.NProc == 0 && s.UID != -1) {
		return errors.New("limits out of range")
	}
	if l.Core != 0 || l.MemLock != 0 || l.MsgQueue != 0 {
		return errors.New("core, memlock and msgqueue limits must be 0")
	}
	if s.Nice < 0 || s.Nice > 19 || len(s.CPUs) > 1024 {
		return errors.New("nice or CPU set out of range")
	}
	for _, c := range s.CPUs {
		if c < 0 || c >= 1024 {
			return errors.New("nice or CPU set out of range")
		}
	}
	abs := func(p string) bool { return p != "" && filepath.IsAbs(p) && filepath.Clean(p) == p }
	switch s.Mode {
	case "exec":
		if !abs(s.Path) || !abs(s.Dir) {
			return errors.New("exec: path and dir must be clean absolute paths")
		}
		for _, a := range append(append([]string{s.Path, s.Dir}, s.Args...), s.Env...) {
			if strings.IndexByte(a, 0) >= 0 {
				return errors.New("exec: NUL byte in the command")
			}
		}
	case "check", "reap":
		if s.Path != "" || s.Dir != "" || len(s.Args) > 0 || len(s.Env) > 0 || s.Nice != 0 || len(s.CPUs) > 0 {
			return fmt.Errorf("%s: takes no command", s.Mode)
		}
		if s.Mode == "reap" && s.UID < 0 {
			return errors.New("reap: needs the sandbox uid")
		}
	default:
		return fmt.Errorf("mode %q", s.Mode)
	}
	return nil
}

// setHelperLimits sets each limit soft and hard alike. syscall.Setrlimit
// (not x/sys) so the Go runtime does not put its own RLIMIT_NOFILE back at
// exec.
func setHelperLimits(l probeLimits) error {
	for _, r := range []struct {
		name string
		res  int
		v    uint64
	}{
		{"data", unix.RLIMIT_DATA, l.Data}, {"fsize", unix.RLIMIT_FSIZE, l.FSize},
		{"nofile", unix.RLIMIT_NOFILE, l.NoFile},
		{"stack", unix.RLIMIT_STACK, l.Stack}, {"core", unix.RLIMIT_CORE, 0},
		{"memlock", unix.RLIMIT_MEMLOCK, 0}, {"msgqueue", unix.RLIMIT_MSGQUEUE, 0},
	} {
		if err := syscall.Setrlimit(r.res, &syscall.Rlimit{Cur: r.v, Max: r.v}); err != nil {
			return fmt.Errorf("limit %s: %v", r.name, err)
		}
	}
	if l.NProc > 0 { // 0: no uid drop (development), left as it is
		if err := syscall.Setrlimit(unix.RLIMIT_NPROC, &syscall.Rlimit{Cur: l.NProc, Max: l.NProc}); err != nil {
			return fmt.Errorf("limit nproc: %v", err)
		}
	}
	return nil
}

// dropPrivileges: setgroups, setgid, setuid (Go applies each to every
// thread), then verifies real, effective and saved ids, the empty group
// list, that uid 0 cannot be taken back, and that no capability is left.
func dropPrivileges(uid, gid int) error {
	if err := syscall.Setgroups([]int{}); err != nil {
		return fmt.Errorf("setgroups: %v", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("setgid %d: %v", gid, err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("setuid %d: %v", uid, err)
	}
	r, e, s := unix.Getresuid()
	if r != uid || e != uid || s != uid {
		return fmt.Errorf("uids are %d/%d/%d after the drop, want %d", r, e, s, uid)
	}
	r, e, s = unix.Getresgid()
	if r != gid || e != gid || s != gid {
		return fmt.Errorf("gids are %d/%d/%d after the drop, want %d", r, e, s, gid)
	}
	if g, err := syscall.Getgroups(); err != nil || len(g) != 0 {
		return fmt.Errorf("supplementary groups left after the drop: %v %v", g, err)
	}
	if err := syscall.Setuid(0); err == nil {
		return errors.New("uid 0 could be taken back after the drop")
	}
	b, err := os.ReadFile("/proc/self/status") // as the sandbox uid
	if err != nil {
		return fmt.Errorf("read own status: %v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, ":")
		switch k {
		case "CapInh", "CapPrm", "CapEff", "CapAmb":
			if strings.Trim(strings.TrimSpace(v), "0") != "" {
				return fmt.Errorf("capabilities left after the drop: %s %s", k, strings.TrimSpace(v))
			}
		}
	}
	return nil
}

// helperCheck reads paths from stdin and prints, as JSON, which of them the
// (dropped) helper may write to: the kernel's own answer (access W_OK as
// the real uid, which the drop made the sandbox uid), so permission bits,
// ACLs and read-only mounts all count.
func helperCheck() error {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	res := checkResult{Writable: []string{}}
	for sc.Scan() {
		res.Checked++
		if res.Checked > probeCheckMaxPaths {
			return fmt.Errorf("more than %d paths", probeCheckMaxPaths)
		}
		p := sc.Text()
		if unix.Access(p, unix.W_OK) == nil {
			res.Count++
			if len(res.Writable) < 10 {
				res.Writable = append(res.Writable, p)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read paths: %v", err)
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}
