package scheduler

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/progfile"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// probe() of a profile script runs a tool of an engine package on the
// scheduler's own machine. This is the one place where Potluck runs a
// program on that machine for an engine, so it is held tight; every rule
// below is listed in docs/script-profiles.md "What runs on the scheduler
// machine" and tested in probe_test.go.
//
//   - Only a tool that the package's engine.json lists under tools/<platform>
//     for this machine's tools platform (ToolsPlatform) can run.
//   - The tool's bytes are copied out of the store into a private folder made
//     for this one probe, hashed while they are copied, and compared with the
//     sha256 and size engine.json lists. The copy is what runs, so the bytes
//     that run are the bytes that were checked (no window between the check
//     and the start). The store's verification stamp is not trusted here.
//   - No shell: the program is started directly with its arguments as a
//     list. Windows scripts (.cmd, .bat), which the OS would hand to cmd.exe,
//     are refused.
//   - A timeout (ProbeTimeout, default 30 s, and never past the script run's
//     own deadline); at the timeout the tool's whole process group is killed.
//   - Output caps: stdout above script.MaxProbeOutput kills the tool and fails
//     the probe; stderr keeps its first 4 KiB, for the error message.
//   - A scrubbed environment: nothing of the scheduler's environment (no
//     keys, no tokens, no PATH) reaches the tool; only HOME and the temp
//     variables pointing at its own folder, and LC_ALL=C.
//   - A fresh temporary working folder, removed afterwards; stdin is empty.
//   - {file:<rel>} tokens in arguments resolve only to model files of the
//     catalog (FilePath); nothing else in the arguments is interpreted.
//   - The sandbox (probe_sandbox.go, probe_helper_linux.go): on Linux with
//     the scheduler as root, the tool runs through the helper as an
//     unprivileged uid/gid with no groups, no capabilities, no_new_privs,
//     RLIMIT_DATA (the memory cap), FSIZE, NPROC, NOFILE, STACK, CORE 0,
//     MEMLOCK 0 and MSGQUEUE 0, and only after a check that the protected
//     folders are not writable as that uid. Elsewhere probe is refused
//     unless the development switch is on.
//   - Wait gives up on the output pipes probeWaitDelay after the tool is
//     gone; the tool's group, and every process of the sandbox uid, is
//     killed after each probe.
//   - A failed probe is not run again for probeFailureBackoff (per script).
//   - At most probeSlots probes run at once.
//   - probe() is reachable only from a kind: script profile's script. Who
//     can write one is in docs/script-profiles.md "Threat model": on a LAN
//     without API keys, anyone on the LAN.

// probeSlots is the most probes that run at the same time. One: the
// sandbox uid's processes are reaped after each probe, and a check runs
// with nothing else of that uid alive.
const probeSlots = 1

// probeStderrMax is how much of a tool's stderr is kept for its error.
const probeStderrMax = 4096

// probeFailureBackoff is how long a failed probe is answered with its
// failure instead of running again (a plan is refreshed every 5 s). An
// edited script, a new engine build or a replaced tool is a different key
// (failureKey), so those try again at once.
const probeFailureBackoff = 5 * time.Minute

// probeFailureMax bounds the failures kept.
const probeFailureMax = 1024

// probeSem bounds concurrent probes across the process.
var probeSem = make(chan struct{}, probeSlots)

// fileToken is a file token of the script runtime in a probe argument.
var fileToken = regexp.MustCompile(`\{file:([^{}]+)\}`)

// probeFailure is a failed probe kept for its backoff.
type probeFailure struct {
	at  time.Time
	err error
}

func (h *probeHost) now() time.Time {
	if h.clock != nil {
		return h.clock()
	}
	return time.Now()
}

// failureKey is a probe's identity for the failure backoff: the asking
// script (probeScope), the engine build and the tool's listed sha256 are in
// it, so an edited script, another active build or a re-imported package
// is a new key.
func failureKey(scope, engine, build, tool, sha string, args []string) string {
	b, _ := json.Marshal(append([]string{scope, engine, build, tool, sha}, args...))
	return string(b)
}

// recentFailure is the kept failure of key, if it is within its backoff.
func (h *probeHost) recentFailure(key string) error {
	h.mu.Lock()
	defer supervise.Unlocked("scheduler", h.mu.Unlock)
	f, ok := h.failed[key]
	if !ok {
		return nil
	}
	now := h.now()
	if now.Sub(f.at) >= probeFailureBackoff {
		delete(h.failed, key)
		return nil
	}
	return fmt.Errorf("%v (failed %s ago; not run again for %s, or until the configuration changes)",
		f.err, now.Sub(f.at).Round(time.Second), (probeFailureBackoff - now.Sub(f.at)).Round(time.Second))
}

func (h *probeHost) noteFailure(key string, err error) {
	h.mu.Lock()
	defer supervise.Unlocked("scheduler", h.mu.Unlock)
	if h.failed == nil {
		h.failed = map[string]probeFailure{}
	}
	now := h.now()
	if len(h.failed) >= probeFailureMax {
		for k, f := range h.failed {
			if now.Sub(f.at) >= probeFailureBackoff {
				delete(h.failed, k)
			}
		}
		if len(h.failed) >= probeFailureMax {
			h.failed = map[string]probeFailure{}
		}
	}
	h.failed[key] = probeFailure{at: now, err: err}
}

// probeScopeKey marks a script run's context with the script that runs.
type probeScopeKey struct{}

// withProbeScope marks ctx with the script source src (runScript), so a
// failure is kept per script: an edited profile script tries its probes
// again at once, while a settings change elsewhere keeps the backoff. A
// new active build is a new key too (the build is in it).
func withProbeScope(ctx context.Context, src string) context.Context {
	sum := sha256.Sum256([]byte(src))
	return context.WithValue(ctx, probeScopeKey{}, hex.EncodeToString(sum[:12]))
}

// withScopeOf marks ctx with scope as it is (probeScope returns it): a
// background probe (probehelpers.go) keeps and finds its failures under the
// asking profile and script text, never under a scope every profile shares.
func withScopeOf(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, probeScopeKey{}, scope)
}

func probeScope(ctx context.Context) string {
	s, _ := ctx.Value(probeScopeKey{}).(string)
	return s
}

// Probe runs tool of the engine build on this machine with args (file
// tokens replaced by the files' real paths) and returns its stdout.
func (h *probeHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	return h.probeWith(ctx, engine, build, tool, args, 0)
}

// probePrep is a probe that passed preflight: what its run needs.
type probePrep struct {
	sb     ProbeSandbox
	mode   probeMode
	src    string
	listed enginestore.File
	real   []string
	key    string // failureKey
}

// preflight checks everything about a probe that can be known on this
// machine before it runs: the store, the tool's listing and file, a Windows
// script, the {file:} arguments, the sandbox mode and a kept failed sandbox
// check, the memory cap and the failure backoff. A probe with helpers
// calls it before any helper starts (probehelpers.go), so a probe that
// cannot run never cycles processes on the nodes.
func (h *probeHost) preflight(ctx context.Context, engine, build, tool string, args []string, memMiB int64) (probePrep, error) {
	var p probePrep
	if h.deps.Engines == nil {
		return p, errors.New("no engine store is configured")
	}
	plat := h.deps.ToolsPlatform
	if plat == "" {
		plat = DefaultToolsPlatform()
	}
	ref := enginestore.Ref{Engine: engine, Build: build}
	// only a tool engine.json lists for this machine's platform
	pkg, ok := h.deps.Engines.Get(ref)
	if !ok {
		return p, fmt.Errorf("engine build %s/%s is not in the store", engine, build)
	}
	listed, ok := listedTool(pkg.Tools[plat], tool)
	if !ok {
		return p, fmt.Errorf("tool %s is not listed by %s/%s for platform %s", tool, engine, build, plat)
	}
	if isWindowsScript(listed.Path) {
		return p, fmt.Errorf("tool %s is a Windows script, which runs through cmd.exe; probe runs programs only", tool)
	}
	src, err := h.deps.Engines.ToolPath(ref, plat, tool)
	if err != nil {
		return p, fmt.Errorf("tool %s of %s/%s for platform %s: %v", tool, engine, build, plat, err)
	}
	if _, err := os.Stat(src); err != nil {
		return p, fmt.Errorf("tool %s of %s/%s for platform %s: %v", tool, engine, build, plat, err)
	}
	real, err := h.probeArgs(args)
	if err != nil {
		return p, err
	}
	sb := h.deps.Sandbox.withDefaults()
	mode, why := h.modeOf(sb)
	if mode == probeRefused {
		return p, fmt.Errorf("tool %s: probe refused: %s", tool, why)
	}
	if mode == probeSandboxed {
		if c := h.lastCheck(); c != nil && c.err != nil && h.now().Sub(c.at) < probeCheckEvery {
			return p, fmt.Errorf("tool %s: probe refused: the sandbox check failed earlier: %v", tool, c.err)
		}
	}
	keyArgs := args
	if memMiB > 0 {
		// memory_mib may only lower the cap (LLM_SCHEDULER_PROBE_MEMORY_MIB)
		if memMiB > sb.MemoryMiB {
			return p, fmt.Errorf("tool %s: memory_mib %d is above this scheduler's probe memory cap of %d MiB (LLM_SCHEDULER_PROBE_MEMORY_MIB); memory_mib may only lower it", tool, memMiB, sb.MemoryMiB)
		}
		sb.MemoryMiB = memMiB
		keyArgs = append(slices.Clone(args), fmt.Sprintf("memory_mib=%d", memMiB))
	}
	key := failureKey(probeScope(ctx), engine, build, tool, listed.SHA256, keyArgs)
	if err := h.recentFailure(key); err != nil {
		return p, err
	}
	return probePrep{sb: sb, mode: mode, src: src, listed: listed, real: real, key: key}, nil
}

// The reasons blockedNow answers. A client reads them, so they name no
// process, path or uid; the error beside them, for the log, does.
const (
	blockedSlot     = "another probe runs on the scheduler's machine now"
	blockedStranger = "a process that is not a probe runs as the probe sandbox's user on the scheduler's machine, so no tool can run (the scheduler's log names it)"
	blockedTempDir  = "the scheduler's machine can make no temporary folder for the tool (the scheduler's log has the error)"
)

// blockedNow says why a probe that passed preflight could not run its tool
// at this moment: the probe slot is taken, a stranger runs as the sandbox
// uid, or no temporary folder can be made. Each passes by itself or once
// someone acts, so the caller waits and asks again; detail is for the log
// (nil: nothing to look at). A failed sandbox check is err instead: it is
// kept and answered as an error, as preflight does from then on. The slot is
// held meanwhile, so no probe of ours is taken for a stranger.
func (h *probeHost) blockedNow(ctx context.Context, p probePrep) (why string, detail, err error) {
	select {
	case probeSem <- struct{}{}:
		defer func() { <-probeSem }()
	default:
		return blockedSlot, nil, nil
	}
	if p.mode == probeSandboxed {
		if err := sandboxUIDFree(p.sb); err != nil {
			return blockedStranger, err, nil
		}
		if err := h.checkSandbox(ctx, p.sb, p.mode); err != nil {
			return "", nil, err
		}
	}
	dir, err := os.MkdirTemp("", "potluck-probe-")
	if err != nil {
		return blockedTempDir, err, nil
	}
	os.RemoveAll(dir)
	return "", nil, nil
}

// probeWith is Probe with the tool's memory cap memMiB (0: the sandbox's).
func (h *probeHost) probeWith(ctx context.Context, engine, build, tool string, args []string, memMiB int64) ([]byte, error) {
	out, _, err := h.probeRun(ctx, engine, build, tool, args, memMiB, 0)
	return out, err
}

// probeRun runs a probe. slotWait is how long it waits for the probe slot
// (0: within the tool's limit, ProbeTimeout, as every plain probe; a helper
// job passes its own, helperSlotWait). ran says whether the tool ran: only
// then is a failure kept for the backoff (here and by the callers in
// probehelpers.go); a probe that never got the slot is tried again.
func (h *probeHost) probeRun(ctx context.Context, engine, build, tool string, args []string, memMiB int64, slotWait time.Duration) (out []byte, ran bool, err error) {
	p, err := h.preflight(ctx, engine, build, tool, args, memMiB)
	if err != nil {
		return nil, false, err
	}
	sb, mode := p.sb, p.mode
	limit := h.deps.ProbeTimeout
	if limit <= 0 {
		limit = 30 * time.Second
	}
	if slotWait > 0 {
		wctx, wcancel := context.WithTimeout(ctx, slotWait)
		select {
		case probeSem <- struct{}{}:
			defer func() { <-probeSem }()
			wcancel()
		case <-wctx.Done():
			wcancel()
			return nil, false, fmt.Errorf("tool %s: no probe slot free within %s", tool, slotWait)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if slotWait <= 0 {
		select {
		case probeSem <- struct{}{}:
			defer func() { <-probeSem }()
		case <-ctx.Done():
			return nil, false, fmt.Errorf("tool %s: no probe slot free within %s", tool, limit)
		}
	}
	if mode == probeSandboxed {
		if err := h.checkSandbox(ctx, sb, mode); err != nil {
			return nil, false, fmt.Errorf("tool %s: %v", tool, err)
		}
		if err := sandboxUIDFree(sb); err != nil { // the uid-wide kill must hit only probes
			return nil, false, fmt.Errorf("tool %s: %v", tool, err)
		}
	} else {
		sb.Logger.Warn("probe runs WITHOUT the sandbox: development switch "+EnvProbeUnsandboxedDev+" is on; never use it on a shared machine",
			"mode", mode.String(), "engine", engine, "build", build, "tool", tool)
	}
	out, ran, err = h.runTool(ctx, sb, mode, tool, limit, p.src, p.listed, p.real)
	if err != nil && ran {
		h.noteFailure(p.key, err)
	}
	return out, ran, err
}

// runTool copies, verifies and runs the tool under mode. ran reports
// whether a failure came from the tool (kept for the backoff).
func (h *probeHost) runTool(ctx context.Context, sb ProbeSandbox, mode probeMode, tool string, limit time.Duration,
	src string, listed enginestore.File, real []string) (out []byte, ran bool, err error) {
	dir, err := os.MkdirTemp("", "potluck-probe-")
	if err != nil {
		return nil, false, fmt.Errorf("tool %s: %v", tool, err)
	}
	defer os.RemoveAll(dir) // after the reap below: nothing of the tool is left writing
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, false, fmt.Errorf("tool %s: %v", tool, err)
	}
	bin, err := copyVerified(src, filepath.Join(dir, "bin"), listed)
	if err != nil {
		return nil, true, fmt.Errorf("tool %s: %v", tool, err)
	}

	env := probeEnv(work)
	var cmd *exec.Cmd
	var feed func(bool)
	var baseline uint64 // sandboxed: the helper's starttime (reapSandboxUID)
	if mode == probeUnsandboxed {
		cmd = exec.Command(bin, real...) // no shell: argv as a list
		cmd.Env = env
	} else {
		spec := sb.helperSpec("exec", mode)
		if err := prepareSandboxDirs(dir, work, bin, spec.UID, spec.GID); err != nil {
			return nil, false, fmt.Errorf("tool %s: sandbox folders: %v", tool, err)
		}
		spec.Dir, spec.Path, spec.Args, spec.Env = work, bin, real, env
		var feedSpec func(bool)
		if cmd, feedSpec, err = sb.helperCmd(spec, env); err != nil {
			return nil, false, fmt.Errorf("tool %s: %v", tool, err)
		}
		feed = func(started bool) {
			// the helper waits for its spec, so it is alive here: its
			// starttime is this probe's baseline (unknown: everything of
			// the uid counts as a stranger, nothing is killed)
			baseline = ^uint64(0)
			if started {
				if t, err := procStartTicks(cmd.Process.Pid); err == nil {
					baseline = t
				}
			}
			feedSpec(started)
		}
	}
	cmd.Dir = work
	cmd.Stdin = nil // the null device
	stdout := newCappedBuffer(script.MaxProbeOutput, false)
	stderr := newCappedBuffer(probeStderrMax, true)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Wait closes the output pipes this long after the tool is gone, even
	// when something it started (outside its group) still holds them.
	cmd.WaitDelay = probeWaitDelay
	probeProcAttr(cmd)
	werr, done := startLocked(cmd, feed)
	if werr != nil {
		return nil, false, fmt.Errorf("tool %s: %v", tool, werr)
	}
	var full bool
	select {
	case werr = <-done:
	case <-ctx.Done():
		killProbe(cmd.Process)
		werr = <-done
	case <-stdout.full:
		killProbe(cmd.Process)
		<-done
		full = true
	}
	if cmd.ProcessState != nil {
		notePeak(ctx, peakKiB(cmd.ProcessState))
	}
	reapProbeGroup(cmd.Process) // anything the tool left running in its group
	if mode == probeSandboxed {
		// and anything of the uid this probe started (also after setsid),
		// unless a stranger runs as that uid
		if err := h.reapSandboxUID(sb, baseline); err != nil {
			return nil, false, fmt.Errorf("tool %s: %v", tool, err)
		}
	}
	if full || stdout.overflow() {
		return nil, true, fmt.Errorf("tool %s: output is more than %d bytes", tool, script.MaxProbeOutput)
	}
	if ctx.Err() != nil {
		return nil, true, fmt.Errorf("tool %s did not finish within %s", tool, limit)
	}
	if errors.Is(werr, exec.ErrWaitDelay) {
		return nil, true, fmt.Errorf("tool %s exited but left a process holding its output open (killed)", tool)
	}
	if werr != nil {
		if msg := bytes.TrimSpace(stderr.b.Bytes()); len(msg) > 0 {
			return nil, true, fmt.Errorf("tool %s: %w: %s", tool, werr, msg)
		}
		return nil, true, fmt.Errorf("tool %s: %w", tool, werr)
	}
	return stdout.b.Bytes(), true, nil
}

func listedTool(files []enginestore.File, name string) (enginestore.File, bool) {
	for _, f := range files {
		if f.Path == name {
			return f, true
		}
	}
	return enginestore.File{}, false
}

func isWindowsScript(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".cmd", ".bat":
		return true
	}
	return false
}

// probeArgs replaces {file:<rel>} tokens with catalog model files' paths.
func (h *probeHost) probeArgs(args []string) ([]string, error) {
	real := make([]string, len(args))
	for i, a := range args {
		var bad error
		real[i] = fileToken.ReplaceAllStringFunc(a, func(tok string) string {
			rel := fileToken.FindStringSubmatch(tok)[1]
			if h.deps.FilePath == nil {
				bad = fmt.Errorf("no model files are known here (%s)", rel)
				return tok
			}
			p, ok := h.deps.FilePath(rel)
			if !ok {
				bad = fmt.Errorf("model file %s is not in the catalog", rel)
				return tok
			}
			return p
		})
		if bad != nil {
			return nil, bad
		}
		if strings.ContainsRune(real[i], 0) {
			return nil, fmt.Errorf("probe argument %d holds a NUL byte", i)
		}
	}
	return real, nil
}

// copyVerified copies the tool at src into a new private folder binDir,
// hashing the bytes as they are written, and returns the copy's path when
// its size and sha256 are the ones engine.json lists.
func copyVerified(src, binDir string, f enginestore.File) (string, error) {
	if li, err := os.Lstat(src); err != nil || !li.Mode().IsRegular() {
		return "", fmt.Errorf("%s is missing or not a regular file", f.Path)
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if err := os.Mkdir(binDir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(binDir, path.Base(f.Path))
	// progfile: the copy is started next, so no child forked for something
	// else may inherit it open for writing ("text file busy").
	out, err := progfile.Create(dst, os.O_EXCL, 0o700)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, f.Size+1))
	if cerr = out.Finish(cerr); cerr != nil {
		return "", cerr
	}
	if n != f.Size {
		return "", fmt.Errorf("%s is not %d bytes as listed", f.Path, f.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
		return "", fmt.Errorf("%s has sha256 %s, listed as %s: not run", f.Path, got, f.SHA256)
	}
	return dst, nil
}

// probeEnv is the whole environment of a probe: nothing inherited.
func probeEnv(work string) []string {
	env := []string{"HOME=" + work, "TMPDIR=" + work, "LC_ALL=C"}
	if runtime.GOOS == "windows" {
		// Windows programs cannot start without SystemRoot; it names the OS
		// folder only.
		env = append(env, "TMP="+work, "TEMP="+work, "USERPROFILE="+work)
		if v := os.Getenv("SystemRoot"); v != "" {
			env = append(env, "SystemRoot="+v)
		}
	}
	return env
}

// cappedBuffer keeps at most max bytes. Past max it either drops the rest
// (drop) or records the overflow and closes full once, so the caller can
// stop the writer.
type cappedBuffer struct {
	b    bytes.Buffer
	max  int
	drop bool
	over bool
	full chan struct{}
}

func newCappedBuffer(max int, drop bool) *cappedBuffer {
	return &cappedBuffer{max: max, drop: drop, full: make(chan struct{})}
}

// overflow is read only after the writer is done (cmd.Wait returned).
func (c *cappedBuffer) overflow() bool { return c.over }

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.max - c.b.Len()
	if len(p) <= room {
		c.b.Write(p)
		return len(p), nil
	}
	if room > 0 {
		c.b.Write(p[:room])
	}
	if !c.drop && !c.over {
		c.over = true
		close(c.full)
	}
	return len(p), nil
}

// probeState is the probe host's mutable part.
type probeState struct {
	mu     sync.Mutex
	failed map[string]probeFailure // failure backoff by failureKey
	check  *sandboxCheck           // the last sandbox check
	clock  func() time.Time        // nil: time.Now (tests)
	goos   string                  // "": runtime.GOOS (tests)
	euid   func() int              // nil: os.Geteuid (tests)
}

// modeOf is the probe mode of sb on this machine.
func (h *probeHost) modeOf(sb ProbeSandbox) (probeMode, string) {
	goos, euid := cmp.Or(h.goos, runtime.GOOS), os.Geteuid
	if h.euid != nil {
		euid = h.euid
	}
	return probeModeOf(sb, goos, euid())
}
