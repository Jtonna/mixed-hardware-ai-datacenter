package modelsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
)

// ProbeCommand is the agent's hidden sub-command that runs one probe.
const ProbeCommand = "probe-read"

// ErrNoModelFile is returned by ProbeRead for a folder with no file.
//
// CONTRACT-QUESTION: the probe "reads the first 4 KiB of one model file"; a
// folder with no file cannot be probed. The agent treats it as unreachable,
// which also catches an empty mount point when the share is not mounted
// (for example a Docker install whose machine-side mount failed under
// "nofail").
var ErrNoModelFile = errors.New("no model file in the folder")

// ProbeRead is the body of the probe process: it reads the first 4 KiB of
// one model file with O_DIRECT, so the answer comes from the server and not
// from a cache. It prefers *.gguf files, in name order. A folder whose models
// all sit in sub-folders (flux/, sd15/) is probed through the first file found
// in them, in name order, at most probeDepth folders down; dot-folders are
// never entered.
func ProbeRead(dir string) error {
	_, err := ProbeReadWith(dir, "", false)
	return err
}

// ProbeReadWith is ProbeRead with what an earlier probe learned: hint, the
// file an earlier probe read, is read again when it is still a regular file
// inside dir (no walk at all); shallow looks only at the top folder (an
// earlier walk found no file anywhere). It returns the file it read.
func ProbeReadWith(dir, hint string, shallow bool) (string, error) {
	p := ""
	if hint != "" && hintOK(dir, hint) {
		p = hint
	} else {
		start := 0
		if shallow {
			start = probeDepth
		}
		var err error
		if p, err = probeFile(dir, start); err != nil {
			return "", err
		}
	}
	if p == "" {
		return "", ErrNoModelFile
	}
	return p, readProbe(p)
}

// hintOK: hint is a regular file inside dir, at most probeDepth folders
// down, through no dot-folder; and dir itself is readable (the read of the
// top folder is the reachability check a walk also makes).
func hintOK(dir, hint string) bool {
	rel, err := filepath.Rel(dir, hint)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) > probeDepth+1 {
		return false
	}
	for _, s := range parts {
		if strings.HasPrefix(s, ".") {
			return false
		}
	}
	if f, err := os.Open(dir); err != nil {
		return false
	} else {
		_, err = f.Readdirnames(1)
		f.Close()
		if err != nil {
			return false
		}
	}
	fi, err := os.Lstat(hint)
	return err == nil && fi.Mode().IsRegular()
}

// readProbe reads the first 4 KiB of p with O_DIRECT when it can.
func readProbe(p string) error {
	f, err := osx.OpenDirect(p)
	if err != nil {
		// Some file systems (tmpfs) refuse O_DIRECT; a dir: source on one
		// of those is read normally.
		f, err = os.Open(p)
		if err != nil {
			return err
		}
	}
	defer f.Close()
	buf := alignedBuf(4096)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return err
	}
	if n == 0 {
		st, _ := f.Stat()
		if st != nil && st.Size() > 0 {
			return fmt.Errorf("read 0 bytes of %s", p)
		}
	}
	return nil
}

// probeDepth is how many sub-folder levels ProbeRead looks into.
const probeDepth = 3

// probeFile returns the file ProbeRead reads in dir ("" when there is none):
// a top-level file first (*.gguf first, then name order), else the first one
// found in the sub-folders, in name order. Only the top folder's read error is
// returned; an unreadable sub-folder is skipped.
func probeFile(dir string, depth int) (string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var names, subs []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		switch {
		case e.Type().IsRegular():
			names = append(names, e.Name())
		case e.IsDir():
			subs = append(subs, e.Name())
		}
	}
	if len(names) > 0 {
		sort.SliceStable(names, func(i, j int) bool {
			gi, gj := strings.HasSuffix(names[i], ".gguf"), strings.HasSuffix(names[j], ".gguf")
			if gi != gj {
				return gi
			}
			return names[i] < names[j]
		})
		return filepath.Join(dir, names[0]), nil
	}
	if depth >= probeDepth {
		return "", nil
	}
	sort.Strings(subs)
	for _, s := range subs {
		if p, err := probeFile(filepath.Join(dir, s), depth+1); err == nil && p != "" {
			return p, nil
		}
	}
	return "", nil
}

// alignedBuf returns a buffer aligned to its size, as O_DIRECT needs.
func alignedBuf(size int) []byte {
	raw := make([]byte, 2*size)
	off := int(uintptr(unsafe.Pointer(&raw[0])) & uintptr(size-1))
	if off != 0 {
		off = size - off
	}
	return raw[off : off+size]
}

// ExecProber runs each probe as a separate short-lived process:
// "<Exe> probe-read <dir> [--hint <file>] [--shallow]". It remembers what the
// probes found, so a probe every few seconds does not walk the folder tree
// each time (costly over NFS): the file read last is read again while it is
// there (--hint), and after a walk that found no file anywhere the probes
// look only at the top folder for EmptyRecheck (--shallow) before walking
// again. The top folder is read by every probe either way.
type ExecProber struct {
	Exe string
	// EmptyRecheck: how long after a walk that found nothing the next walk
	// waits (default 60 s).
	EmptyRecheck time.Duration
	Now          func() time.Time // default time.Now

	mu         sync.Mutex
	hint       map[string]string    // dir -> file read by the last probe
	emptyUntil map[string]time.Time // dir -> no walk before
}

func (e *ExecProber) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// args are the probe process's arguments for dir.
func (e *ExecProber) args(dir string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := []string{ProbeCommand, dir}
	if h := e.hint[dir]; h != "" {
		a = append(a, "--hint", h)
	} else if e.now().Before(e.emptyUntil[dir]) {
		a = append(a, "--shallow")
	}
	return a
}

// learn records a probe's outcome: the file it read, or that a walk found
// no file.
func (e *ExecProber) learn(dir string, shallow bool, read string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.hint == nil {
		e.hint, e.emptyUntil = map[string]string{}, map[string]time.Time{}
	}
	switch {
	case err == nil && read != "":
		e.hint[dir] = read
		delete(e.emptyUntil, dir)
	case err != nil && strings.Contains(err.Error(), ErrNoModelFile.Error()):
		delete(e.hint, dir)
		if !shallow {
			d := e.EmptyRecheck
			if d == 0 {
				d = time.Minute
			}
			e.emptyUntil[dir] = e.now().Add(d)
		}
	}
}

type execProbe struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (p *execProbe) Done() <-chan struct{} { return p.done }
func (p *execProbe) Err() error            { <-p.done; return p.err }
func (p *execProbe) Kill() {
	select {
	case <-p.done:
	default:
		p.cmd.Process.Kill() // a process in D state on a hard mount dies when the server answers
	}
}

// Start implements ProbeStarter.
func (e *ExecProber) Start(dir string) (ProbeHandle, error) {
	args := e.args(dir)
	shallow := args[len(args)-1] == "--shallow"
	cmd := exec.Command(e.Exe, args...)
	var stderr, stdout strings.Builder
	cmd.Stderr = &stderr
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProbe{cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				err = fmt.Errorf("%w: %s", err, msg)
			}
		}
		e.learn(dir, shallow, strings.TrimSpace(stdout.String()), err)
		p.err = err
		close(p.done)
	}()
	return p, nil
}

// ExecMounter mounts with the mount and umount commands.
type ExecMounter struct {
	Cmd       osx.Commander
	MountInfo string // default /proc/self/mountinfo
}

// IsMounted implements Mounter.
func (m ExecMounter) IsMounted(path string) (bool, error) { return osx.IsMountPoint(m.MountInfo, path) }

// MountSource implements Mounter.
func (m ExecMounter) MountSource(path string) (string, bool, error) {
	return osx.MountSource(m.MountInfo, path)
}

// Mount implements Mounter.
func (m ExecMounter) Mount(ctx context.Context, args []string) error {
	_, err := m.Cmd.Run(ctx, "mount", args...)
	return err
}

// Unmount implements Mounter (never lazy).
func (m ExecMounter) Unmount(ctx context.Context, path string) error {
	_, err := m.Cmd.Run(ctx, "umount", path)
	return err
}

// MkdirAll implements Mounter.
func (ExecMounter) MkdirAll(path string) error { return os.MkdirAll(path, 0o755) }
