package scheduler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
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
//   - At most probeSlots probes run at once.
//   - probe() is reachable only from a kind: script profile's script, which
//     only a person with the settings permission can write; a request names
//     a model and never carries script text or probe arguments.

// probeSlots is the most probes that run at the same time.
const probeSlots = 2

// probeStderrMax is how much of a tool's stderr is kept for its error.
const probeStderrMax = 4096

// probeSem bounds concurrent probes across the process.
var probeSem = make(chan struct{}, probeSlots)

// fileToken is a file token of the script runtime in a probe argument.
var fileToken = regexp.MustCompile(`\{file:([^{}]+)\}`)

// Probe runs tool of the engine build on this machine with args (file
// tokens replaced by the files' real paths) and returns its stdout.
func (h *probeHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	if h.deps.Engines == nil {
		return nil, errors.New("no engine store is configured")
	}
	plat := h.deps.ToolsPlatform
	if plat == "" {
		plat = DefaultToolsPlatform()
	}
	ref := enginestore.Ref{Engine: engine, Build: build}
	// only a tool engine.json lists for this machine's platform
	pkg, ok := h.deps.Engines.Get(ref)
	if !ok {
		return nil, fmt.Errorf("engine build %s/%s is not in the store", engine, build)
	}
	listed, ok := listedTool(pkg.Tools[plat], tool)
	if !ok {
		return nil, fmt.Errorf("tool %s is not listed by %s/%s for platform %s", tool, engine, build, plat)
	}
	if isWindowsScript(listed.Path) {
		return nil, fmt.Errorf("tool %s is a Windows script, which runs through cmd.exe; probe runs programs only", tool)
	}
	src, err := h.deps.Engines.ToolPath(ref, plat, tool)
	if err != nil {
		return nil, fmt.Errorf("tool %s of %s/%s for platform %s: %v", tool, engine, build, plat, err)
	}
	real, err := h.probeArgs(args)
	if err != nil {
		return nil, err
	}

	limit := h.deps.ProbeTimeout
	if limit <= 0 {
		limit = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	select {
	case probeSem <- struct{}{}:
		defer func() { <-probeSem }()
	case <-ctx.Done():
		return nil, fmt.Errorf("tool %s: no probe slot free within %s", tool, limit)
	}

	dir, err := os.MkdirTemp("", "potluck-probe-")
	if err != nil {
		return nil, fmt.Errorf("tool %s: %v", tool, err)
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, fmt.Errorf("tool %s: %v", tool, err)
	}
	bin, err := copyVerified(src, filepath.Join(dir, "bin"), listed)
	if err != nil {
		return nil, fmt.Errorf("tool %s of %s/%s: %v", tool, engine, build, err)
	}

	cmd := exec.Command(bin, real...) // no shell: argv as a list
	cmd.Dir = work
	cmd.Env = probeEnv(work)
	cmd.Stdin = nil // the null device
	out := newCappedBuffer(script.MaxProbeOutput, false)
	stderr := newCappedBuffer(probeStderrMax, true)
	cmd.Stdout, cmd.Stderr = out, stderr
	probeProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tool %s: %v", tool, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var werr error
	select {
	case werr = <-done:
	case <-ctx.Done():
		killProbe(cmd.Process)
		werr = <-done
	case <-out.full:
		killProbe(cmd.Process)
		<-done
		return nil, fmt.Errorf("tool %s: output is more than %d bytes", tool, script.MaxProbeOutput)
	}
	reapProbeGroup(cmd.Process) // anything the tool left running in its group
	if out.overflow() {
		return nil, fmt.Errorf("tool %s: output is more than %d bytes", tool, script.MaxProbeOutput)
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("tool %s did not finish within %s", tool, limit)
	}
	if werr != nil {
		if msg := bytes.TrimSpace(stderr.b.Bytes()); len(msg) > 0 {
			return nil, fmt.Errorf("tool %s: %v: %s", tool, werr, msg)
		}
		return nil, fmt.Errorf("tool %s: %v", tool, werr)
	}
	return out.b.Bytes(), nil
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
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, f.Size+1))
	if err := out.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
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
