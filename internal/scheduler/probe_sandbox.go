package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// The probe sandbox (docs/script-profiles.md "What runs on the scheduler
// machine" and "Threat model"). On Linux, with the scheduler running as
// root, every probe tool is started through a helper: the scheduler binary
// re-executed with ProbeHelperArg (probe_helper_linux.go). The helper sets
// the resource limits below, drops to an unprivileged uid and gid with no
// supplementary groups, sets no_new_privs and the parent-death signal,
// changes to the probe's working folder and execs the tool. Before the
// first probe, and again every probeCheckEvery, the scheduler has the
// helper check, as that uid, that none of the protected folders (data,
// history, child logs, models, engine store, programs) nor anything in them
// is writable; when one is, probe is refused with the paths.
//
// Anywhere else (Windows and macOS development machines, or Linux with the
// scheduler not running as root) probe is refused, unless the development
// switch ProbeSandbox.UnsandboxedDev is on: then the tool runs without the
// uid drop (on Linux still with the limits and no_new_privs, through the
// helper) and every probe logs a warning.

// ProbeHelperArg is the one argument of the helper process. Nothing else is
// accepted on its command line; its parameters come on file descriptor 3.
const ProbeHelperArg = "__potluck-probe-helper"

// Defaults of ProbeSandbox.
const (
	DefaultProbeUID       = 64999 // dedicated: unused on the host (RLIMIT_NPROC counts the uid host-wide)
	DefaultProbeGID       = 64999
	DefaultProbeMemoryMiB = 2048
	probeFileSizeMiB      = 64  // RLIMIT_FSIZE: the largest file the tool may write
	probeProcesses        = 64  // RLIMIT_NPROC: processes and threads of the sandbox uid
	probeOpenFiles        = 256 // RLIMIT_NOFILE
	probeStackMiB         = 8   // RLIMIT_STACK (also glibc's default thread stack)
	// probeWaitDelay is how long Wait waits for the tool's output pipes
	// after it exited (or was killed) before closing them: a descendant that
	// escaped the process group cannot hold a probe slot.
	probeWaitDelay = 3 * time.Second
	// probeCheckEvery is how long a sandbox check's answer is kept.
	probeCheckEvery = 10 * time.Minute
	// probeCheckMaxPaths bounds the protected paths one check looks at.
	probeCheckMaxPaths = 500000
	// probeHelperExit is the helper's exit status when it refuses to run.
	probeHelperExit = 125
)

// ProbeSandbox is how probe tools are held (ScriptDeps.Sandbox). The zero
// value is the production sandbox with its defaults and no protected
// folders.
type ProbeSandbox struct {
	// UID and GID the tool runs as on Linux (zero or less: 64999). Use ids
	// that nothing else on the machine runs as: after every probe each
	// process of UID is killed.
	UID, GID int
	// MemoryMiB is the tool's RLIMIT_DATA in MiB (zero or less: 2048): its
	// private writable memory (heap, anonymous maps, private writable file
	// maps). Read-only maps of model files do not count.
	MemoryMiB int64
	// ProtectedDirs are folders the sandbox uid must not be able to write
	// to, nor anything in them, nor their parents; probe is refused when it
	// can.
	ProtectedDirs []string
	// UnsandboxedDev lets probe run where the sandbox is not available
	// (development machines). Off by default; each probe then logs a
	// warning.
	UnsandboxedDev bool
	// Helper is the helper's command line; nil: /proc/self/exe
	// ProbeHelperArg. Tests set it.
	Helper []string
	// Logger gets the sandbox's mode and refusals (nil: slog.Default()).
	Logger *slog.Logger
	// MemoryMaxMiB is the most a probe call may ask for as its memory cap
	// (probe(..., memory_mib=)); zero or less: MemoryMiB, so no call can
	// raise it. Read only from the environment at start.
	MemoryMaxMiB int64
}

func (sb ProbeSandbox) withDefaults() ProbeSandbox {
	if sb.UID <= 0 {
		sb.UID = DefaultProbeUID
	}
	if sb.GID <= 0 {
		sb.GID = DefaultProbeGID
	}
	if sb.MemoryMiB <= 0 {
		sb.MemoryMiB = DefaultProbeMemoryMiB
	}
	if sb.MemoryMaxMiB <= 0 {
		sb.MemoryMaxMiB = sb.MemoryMiB
	}
	if len(sb.Helper) == 0 {
		sb.Helper = []string{"/proc/self/exe", ProbeHelperArg}
	}
	if sb.Logger == nil {
		sb.Logger = slog.Default()
	}
	return sb
}

// probeMode is how a probe runs on this machine.
type probeMode int

const (
	probeRefused     probeMode = iota
	probeSandboxed             // Linux as root: helper, limits, uid drop
	probeLimitsOnly            // Linux not root, dev switch: helper, limits, no uid drop
	probeUnsandboxed           // other OS, dev switch: started directly
)

func (m probeMode) String() string {
	switch m {
	case probeSandboxed:
		return "sandboxed"
	case probeLimitsOnly:
		return "development: limits only, no uid drop"
	case probeUnsandboxed:
		return "development: unsandboxed"
	}
	return "refused"
}

// probeModeOf is the mode on this machine for sb, and the reason when
// refused. euid is os.Geteuid() (-1 on Windows).
func probeModeOf(sb ProbeSandbox, goos string, euid int) (probeMode, string) {
	if goos == "linux" {
		switch {
		case euid == 0:
			return probeSandboxed, ""
		case sb.UnsandboxedDev:
			return probeLimitsOnly, ""
		}
		return probeRefused, fmt.Sprintf("the scheduler does not run as root, so the probe sandbox cannot run the tool as uid %d; "+
			"on a development machine set %s=1 to run tools as the scheduler's own user", sb.withDefaults().UID, EnvProbeUnsandboxedDev)
	}
	if sb.UnsandboxedDev {
		return probeUnsandboxed, ""
	}
	return probeRefused, fmt.Sprintf("the probe sandbox exists only on Linux; on a development machine set %s=1 to run tools unsandboxed as the scheduler's own user", EnvProbeUnsandboxedDev)
}

// ProbeSandboxMode describes the mode probes run in on this machine, for the
// start-up log.
func ProbeSandboxMode(sb ProbeSandbox) string {
	m, why := probeModeOf(sb, runtime.GOOS, os.Geteuid())
	if m == probeRefused {
		return "refused: " + why
	}
	return m.String()
}

// EnvProbeUnsandboxedDev is the development switch's environment variable
// (read in cmd/llm-scheduler).
const EnvProbeUnsandboxedDev = "LLM_SCHEDULER_PROBE_UNSANDBOXED_DEV"

// probeLimits are the helper's resource limits, soft and hard alike (the
// tool cannot raise them), in bytes or counts.
type probeLimits struct {
	Data     uint64 `json:"data"`
	FSize    uint64 `json:"fsize"`
	NProc    uint64 `json:"nproc"`
	NoFile   uint64 `json:"nofile"`
	Stack    uint64 `json:"stack"`
	Core     uint64 `json:"core"`     // always 0
	MemLock  uint64 `json:"memlock"`  // always 0: no mlock of model pages
	MsgQueue uint64 `json:"msgqueue"` // always 0: no POSIX message queues
}

func (sb ProbeSandbox) limits() probeLimits {
	return probeLimits{Data: uint64(sb.MemoryMiB) << 20, FSize: probeFileSizeMiB << 20, NProc: probeProcesses,
		NoFile: probeOpenFiles, Stack: probeStackMiB << 20}
}

// probeHelperSpec is everything the helper is told, as JSON on fd 3.
type probeHelperSpec struct {
	V      int         `json:"v"`      // 1
	Mode   string      `json:"mode"`   // exec, check or reap
	Parent int         `json:"parent"` // the scheduler's pid: the helper's parent
	UID    int         `json:"uid"`    // -1 with GID -1: no drop (allowed only when the helper is not root)
	GID    int         `json:"gid"`
	Limits probeLimits `json:"limits"`
	Dir    string      `json:"dir,omitempty"`  // exec: the working folder
	Path   string      `json:"path,omitempty"` // exec: the verified tool copy
	Args   []string    `json:"args,omitempty"` // exec: argv after argv[0]
	Env    []string    `json:"env,omitempty"`  // exec: the whole environment
	Nice   int         `json:"nice,omitempty"` // exec: the nice value (0..19), with RLIMIT_NICE 0 so it is not lowered again
	CPUs   []int       `json:"cpus,omitempty"` // exec: the CPU set (empty: left as it is)
}

// helperSpec is a spec for mode under m.
func (sb ProbeSandbox) helperSpec(mode string, m probeMode) probeHelperSpec {
	s := probeHelperSpec{V: 1, Mode: mode, Parent: os.Getpid(), UID: sb.UID, GID: sb.GID, Limits: sb.limits()}
	if m != probeSandboxed {
		// no uid drop: RLIMIT_NPROC would count every process of the
		// scheduler's own user, so it is left as it is
		s.UID, s.GID, s.Limits.NProc = -1, -1, 0
	}
	return s
}

// helperCmd is the helper's command for spec: spec goes on fd 3 through a
// pipe. The returned function, called after Start (or after a failed
// Start), closes the parent's read end and feeds the spec.
func (sb ProbeSandbox) helperCmd(spec probeHelperSpec, env []string) (*exec.Cmd, func(started bool), error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(sb.Helper[0], sb.Helper[1:]...)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{r}
	feed := func(started bool) {
		r.Close()
		if !started {
			w.Close()
			return
		}
		go func() { w.Write(b); w.Close() }() // a helper that dies early gets EPIPE here, harmlessly
	}
	return cmd, feed, nil
}

// runHelper runs a short helper (check, reap) with stdin and returns its
// stdout. It is bounded by ctx and probeWaitDelay.
func (sb ProbeSandbox) runHelper(ctx context.Context, spec probeHelperSpec, stdin []byte) ([]byte, error) {
	cmd, feed, err := sb.helperCmd(spec, []string{"LC_ALL=C"})
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(stdin)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr // our own helper: short
	cmd.WaitDelay = probeWaitDelay
	cmd.Dir = "/"
	probeProcAttr(cmd)
	werr, done := startLocked(cmd, feed)
	if werr == nil {
		select {
		case werr = <-done:
		case <-ctx.Done():
			killProbe(cmd.Process)
			werr = <-done
		}
	}
	if werr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > probeStderrMax {
			msg = msg[:probeStderrMax]
		}
		return nil, fmt.Errorf("probe sandbox helper (%s): %v: %s", spec.Mode, werr, msg)
	}
	return out.Bytes(), nil
}

// startLocked starts cmd on a goroutine locked to its OS thread and waits
// for it there, so the thread that forked the child lives until the child
// is reaped: on Linux the parent-death signal (Pdeathsig) fires when that
// thread exits, not when the process does, so a thread the Go runtime
// retired mid-probe would otherwise kill the tool early (and an unlocked
// thread could be any). feed runs right after Start.
func startLocked(cmd *exec.Cmd, feed func(started bool)) (error, <-chan error) {
	started := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread() // only after Wait: the child is reaped
		err := cmd.Start()
		if feed != nil {
			feed(err == nil)
		}
		started <- err
		if err != nil {
			return
		}
		done <- cmd.Wait()
	}()
	return <-started, done
}

// sandboxCheck is the cached answer of the last sandbox check.
type sandboxCheck struct {
	at  time.Time
	err error
}

// checkResult is what the helper's check mode prints.
type checkResult struct {
	Checked  int      `json:"checked"`
	Writable []string `json:"writable"` // the first few
	Count    int      `json:"writable_count"`
}

// protectedPaths lists, as root, each protected folder, its parents and
// everything in it (symbolic links are not followed and not listed: writing
// through one writes its target, which is listed if it is inside). A parent
// with the sticky bit (such as /tmp) is left out: there the kernel lets only
// an entry's owner rename or remove it, so the sandbox uid can add files
// but cannot replace the protected folder.
func protectedPaths(dirs []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(p string) error {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
			if len(out) > probeCheckMaxPaths {
				return fmt.Errorf("more than %d paths to check in the protected folders", probeCheckMaxPaths)
			}
		}
		return nil
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		} else if errors.Is(err, fs.ErrNotExist) {
			continue // a folder that does not exist (yet) holds nothing
		} else {
			return nil, err
		}
		for p := filepath.Dir(abs); ; p = filepath.Dir(p) {
			if st, err := os.Stat(p); err != nil || st.Mode()&fs.ModeSticky == 0 {
				if err := add(p); err != nil {
					return nil, err
				}
			}
			if p == filepath.Dir(p) {
				break
			}
		}
		err = filepath.WalkDir(abs, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				if p == abs {
					return err
				}
				return nil // unreadable even to root: skipped
			}
			if e.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			return add(p)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// lastCheck is the kept sandbox check, nil before the first.
func (h *probeHost) lastCheck() *sandboxCheck {
	h.mu.Lock()
	defer supervise.Unlocked("scheduler", h.mu.Unlock)
	return h.check
}

// keepCheck keeps a sandbox check's answer and says whether it changed
// from pass to fail or back (or is the first).
func (h *probeHost) keepCheck(at time.Time, err error) bool {
	h.mu.Lock()
	defer supervise.Unlocked("scheduler", h.mu.Unlock)
	changed := h.check == nil || (h.check.err == nil) != (err == nil)
	h.check = &sandboxCheck{at: at, err: err}
	return changed
}

// checkSandbox has the helper check, as the sandbox uid, that no protected
// path is writable. The answer is kept for probeCheckEvery. The caller holds
// a probe slot, so nothing else runs as the sandbox uid meanwhile.
func (h *probeHost) checkSandbox(ctx context.Context, sb ProbeSandbox, m probeMode) error {
	now := h.now()
	c := h.lastCheck()
	if c != nil && now.Sub(c.at) < probeCheckEvery {
		return c.err
	}
	err := h.runCheck(ctx, sb, m)
	if ctx.Err() != nil && err != nil {
		return err // not kept: the run's deadline, not the machine
	}
	if h.keepCheck(now, err) {
		if err != nil {
			sb.Logger.Error("probe refused: the sandbox check failed", "err", err)
		} else {
			sb.Logger.Info("probe sandbox active", "mode", m.String(), "uid", sb.UID, "gid", sb.GID, "memory_mib", sb.MemoryMiB,
				"protected", strings.Join(sb.ProtectedDirs, ","))
		}
	}
	return err
}

func (h *probeHost) runCheck(ctx context.Context, sb ProbeSandbox, m probeMode) error {
	paths, err := protectedPaths(sb.ProtectedDirs)
	if err != nil {
		return fmt.Errorf("probe refused: cannot list the protected folders: %v", err)
	}
	var in bytes.Buffer
	for _, p := range paths {
		if strings.ContainsAny(p, "\n\x00") {
			return fmt.Errorf("probe refused: protected path %q holds a line break", p)
		}
		in.WriteString(p)
		in.WriteByte('\n')
	}
	out, err := sb.runHelper(ctx, sb.helperSpec("check", m), in.Bytes())
	if err != nil {
		return fmt.Errorf("probe refused: the sandbox check did not run: %v", err)
	}
	var res checkResult
	if err := json.Unmarshal(out, &res); err != nil {
		return fmt.Errorf("probe refused: the sandbox check answered %q: %v", out, err)
	}
	if res.Checked != len(paths) {
		return fmt.Errorf("probe refused: the sandbox check looked at %d of %d paths", res.Checked, len(paths))
	}
	if res.Count > 0 {
		more := ""
		if n := res.Count - len(res.Writable); n > 0 {
			more = fmt.Sprintf(" and %d more", n)
		}
		return fmt.Errorf("probe refused: as uid %d the tool could write to %s%s; remove write access for others (chmod o-w) or give these paths to another owner",
			sb.UID, strings.Join(res.Writable, ", "), more)
	}
	return nil
}

// reapSandboxUID ends what this probe left of the sandbox uid. The uid was
// proven free of processes before the probe (sandboxUIDFree) and the probe
// slot is held, so a process of that uid that started at or after the
// probe's helper (baseline: the helper's starttime, clock ticks since boot,
// from /proc, so both sides of the comparison come from the same clock)
// belongs to this probe, also one that called setsid. One that started
// before is a stranger: then nothing is killed or removed and the probe is
// refused. Otherwise every process of the uid is killed (kill(-1) as that
// uid), and once they are gone the files and folders that uid owns under
// /tmp, /var/tmp and /dev/shm are removed. A process of that uid started by
// someone else after the baseline, in the probe's own seconds, would count
// as the probe's.
func (h *probeHost) reapSandboxUID(sb ProbeSandbox, baseline uint64) error {
	procs, err := sandboxUIDProcs(sb.UID)
	if err != nil {
		return fmt.Errorf("probe refused: cannot list the processes of uid %d, so nothing of the tool was killed: %v", sb.UID, err)
	}
	var strangers []uidProc
	for _, p := range procs {
		if p.start < baseline {
			strangers = append(strangers, p)
		}
	}
	if len(strangers) > 0 {
		msg := fmt.Sprintf("probe refused: %s runs as uid %d and started before this probe; nothing of uid %d was killed or removed",
			describeProcs(strangers), sb.UID, sb.UID)
		sb.Logger.Error(msg, "uid", sb.UID)
		return errors.New(msg)
	}
	if len(procs) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := sb.runHelper(ctx, sb.helperSpec("reap", probeSandboxed), nil); err != nil {
			sb.Logger.Warn("probe: could not kill what the tool left running", "uid", sb.UID, "err", err)
		}
		if left := waitUIDGone(sb.UID, 5*time.Second); len(left) > 0 {
			return fmt.Errorf("probe: %s of uid %d still runs after the kill; its files are kept", describeProcs(left), sb.UID)
		}
		sb.Logger.Info("probe: killed what the tool left running", "uid", sb.UID, "processes", describeProcs(procs))
	}
	n, err := cleanUIDFiles(sb.UID, probeTempRoots...)
	if err != nil {
		sb.Logger.Warn("probe: could not remove all the tool's temporary files", "uid", sb.UID, "err", err)
	}
	if n > 0 {
		sb.Logger.Info("probe: removed the tool's temporary files", "uid", sb.UID, "entries", n)
	}
	return nil
}

// probeTempRoots are the world-writable folders whose sandbox-uid entries
// are removed after each probe.
var probeTempRoots = []string{"/tmp", "/var/tmp", "/dev/shm"}

// envProbeUIDName is the setting that moves the sandbox to another uid
// (read in cmd/llm-scheduler).
const envProbeUIDName = "LLM_SCHEDULER_PROBE_UID"

// prepareSandboxDirs hands the probe's folders to the sandbox: the probe
// folder root-owned and only traversable (0711), the tool's folder and copy
// root-owned and read/execute only (0755, 0555), the working folder owned
// by the sandbox uid (0700). The tool cannot change its own bytes.
func prepareSandboxDirs(dir, work, bin string, uid, gid int) error {
	for _, c := range []struct {
		p    string
		mode os.FileMode
	}{{dir, 0o711}, {filepath.Dir(bin), 0o755}, {bin, 0o555}, {work, 0o700}} {
		if err := os.Chmod(c.p, c.mode); err != nil {
			return err
		}
	}
	if uid >= 0 {
		return os.Chown(work, uid, gid)
	}
	return nil
}
