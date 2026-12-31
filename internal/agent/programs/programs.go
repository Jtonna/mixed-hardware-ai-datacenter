// Package programs fetches and verifies the programs Potluck hands out
// (agent contract 5.3): llama-server, rpc-server and the exporters.
//
// Rules implemented here:
//   - at start, every *.part file in the program folder is deleted (nothing
//     is resumed) and the files held are re-hashed;
//   - fetching happens only while the node is idle;
//   - free space is checked first;
//   - a download goes to a file of its own, <name>.<unique>.part, is checked against the sha256 from the
//     registration, renamed into place and made executable;
//   - a failed check is retried three times, then reported; every failed
//     attempt is reported at once (programs_error says it is retried);
//   - a download that receives nothing for IdleTimeout fails that attempt;
//   - while it works, Status says what it does ("downloading llama-server:
//     112 of 250 MiB, attempt 1 of 3"), for the heartbeat's programs_status;
//   - the agent never runs a file whose check failed (Path only returns
//     verified files);
//   - the llama programs' shared libraries are checked before ready (5.2);
//   - an old release folder is deleted only after the new one is verified
//     and when no launch exists.
package programs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/progfile"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Config configures a Manager.
type Config struct {
	Root     string // folder holding one sub-folder per release
	Release  string // the agent's release
	BaseURL  string // "http://<potluck addr:port>"; program paths are appended
	Client   *http.Client
	Retries  int // attempts per file; default 3
	DiskFree func(path string) (uint64, error)
	// MissingLibs returns the shared libraries a program needs that are
	// absent. Nil skips the check.
	MissingLibs func(path string) ([]string, error)
	// LibChecked lists the programs whose libraries are checked.
	LibChecked []string
	Logger     *slog.Logger
	// RetryWait is the pause between attempts; default 2s.
	RetryWait time.Duration
	// IdleTimeout fails a download attempt that receives no byte for this
	// long (also while it waits for the answer's headers); default 60s.
	IdleTimeout time.Duration
}

// DefaultIdleTimeout is Config.IdleTimeout's default.
const DefaultIdleTimeout = 60 * time.Second

// Manager holds the program set of one release.
type Manager struct {
	cfg Config
	log *slog.Logger

	mu       sync.Mutex
	held     map[string]string                  // name -> sha256 of the file on disk
	verified map[string]agentproto.ProgramEntry // checked against the current answer
	ready    bool
	errMsg   string

	// What Sync is doing, for Status. got is written by the download.
	phase             string // "", phaseWaitIdle, phaseDownload, phaseLibs
	cur               string // the file being downloaded
	curIdx, curCount  int
	attempt           int
	total, waitingFor int64
	got               atomic.Int64

	// parts numbers the part files of this process: every attempt has its
	// own, so a cancelled Sync that is still ending never touches the file
	// of the one that replaced it.
	parts atomic.Int64
	// install is held from the last look at a Sync's context to the rename.
	// A Sync passes it first, so an earlier one, cancelled by then, has
	// either renamed already or will not.
	install sync.Mutex
}

const (
	phaseWaitIdle = "wait-idle"
	phaseDownload = "download"
	phaseRetry    = "retry-wait"
	phaseLibs     = "libs"
)

// New returns a Manager.
func New(cfg Config) *Manager {
	if cfg.Retries <= 0 {
		cfg.Retries = 3
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Minute}
	}
	if cfg.RetryWait == 0 {
		cfg.RetryWait = 2 * time.Second
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	l := cfg.Logger
	if l == nil {
		l = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Manager{cfg: cfg, log: l, held: map[string]string{}, verified: map[string]agentproto.ProgramEntry{}}
}

// Dir is the current release's folder.
func (m *Manager) Dir() string { return filepath.Join(m.cfg.Root, m.cfg.Release) }

// Prepare runs at agent start: delete *.part files, re-hash what is held.
// It returns the held programs for the registration.
func (m *Manager) Prepare() ([]agentproto.ProgramHash, error) {
	if err := os.MkdirAll(m.Dir(), 0o755); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(m.Dir())
	if err != nil {
		return nil, err
	}
	held := map[string]string{}
	for _, e := range ents {
		p := filepath.Join(m.Dir(), e.Name())
		if strings.HasSuffix(e.Name(), ".part") {
			os.Remove(p)
			continue
		}
		if !e.Type().IsRegular() {
			continue
		}
		sum, err := hashFile(p)
		if err != nil {
			continue
		}
		held[e.Name()] = sum
	}
	m.mu.Lock()
	m.held = held
	m.mu.Unlock()
	return m.Held(), nil
}

// Held returns the held programs, sorted by name.
func (m *Manager) Held() []agentproto.ProgramHash {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []agentproto.ProgramHash{}
	for n, s := range m.held {
		out = append(out, agentproto.ProgramHash{Name: n, SHA256: s})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Ready reports programs_ready.
func (m *Manager) Ready() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.ready }

// Error reports programs_error, nil when none.
func (m *Manager) Error() *string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.errMsg == "" {
		return nil
	}
	s := m.errMsg
	return &s
}

// Status says what Sync is doing right now, "" when it does nothing: the
// heartbeat's programs_status. While a download runs it names the file, the
// bytes received so far and the attempt.
func (m *Manager) Status() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.phase {
	case phaseWaitIdle:
		return fmt.Sprintf("waiting for the node to be idle before downloading %d programs (%d MiB)", m.curCount, mibUp(m.waitingFor))
	case phaseDownload:
		return fmt.Sprintf("downloading %s (file %d of %d): %d of %d MiB, attempt %d of %d",
			m.cur, m.curIdx, m.curCount, m.got.Load()>>20, mibUp(m.total), m.attempt, m.cfg.Retries)
	case phaseRetry:
		return fmt.Sprintf("waiting %s before attempt %d of %d of %s (file %d of %d, %d MiB)",
			m.cfg.RetryWait, m.attempt, m.cfg.Retries, m.cur, m.curIdx, m.curCount, mibUp(m.total))
	case phaseLibs:
		return "checking the programs' shared libraries"
	}
	return ""
}

// mibUp is n bytes in MiB, rounded up, so a total is never shown as 0 MiB.
// The bytes received are shown rounded down, so they never pass the total;
// for a size that is not a whole number of MiB the two figures do not meet
// even at the end (a 250.5 MiB file ends at "250 of 251 MiB").
func mibUp(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n + 1<<20 - 1) >> 20
}

func (m *Manager) setPhase(phase string) {
	m.mu.Lock()
	m.phase = phase
	m.mu.Unlock()
}

// Path returns the path of a verified program.
func (m *Manager) Path(name string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.verified[name]; !ok {
		return "", false
	}
	return filepath.Join(m.Dir(), name), true
}

// VerifiedFiles maps the path of every verified program to its sha256: bytes
// the agent checked, which an engine set may share by hard link (enginesets
// Config.Shared). A program is replaced by renaming a new file over its name,
// never rewritten in place, so a link keeps the bytes it was made with.
func (m *Manager) VerifiedFiles() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.verified))
	for name, e := range m.verified {
		out[filepath.Join(m.Dir(), name)] = e.SHA256
	}
	return out
}

// Build returns a verified program's build string.
func (m *Manager) Build(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.verified[name].Build
}

// setError ends a Sync that failed. Like the ready mark it looks at the
// Sync's context under mu: the Sync that replaced a cancelled one takes mu
// when it begins, so a cancelled one marks nothing after that.
func (m *Manager) setError(ctx context.Context, format string, a ...any) error {
	msg := fmt.Sprintf(format, a...)
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	m.errMsg, m.ready = msg, false
	m.mu.Unlock()
	m.log.Error("programs", "error", msg)
	return errors.New(msg)
}

func validName(n string) bool {
	return n != "" && !strings.ContainsAny(n, `/\`) && n != "." && n != ".." && !strings.HasSuffix(n, ".part")
}

// Sync brings the held set in line with the registration answer. waitIdle
// blocks until the node is idle (fetching happens only then) and returns
// false when ctx ended. On success the set is verified and ready; on failure
// programs_error says why.
func (m *Manager) Sync(ctx context.Context, entries []agentproto.ProgramEntry, waitIdle func(context.Context) bool) error {
	m.mu.Lock()
	if err := ctx.Err(); err != nil { // as in setError: the next Sync may be done already
		m.mu.Unlock()
		return err
	}
	m.ready = false
	m.mu.Unlock()
	defer m.setPhase("")
	m.install.Lock()
	m.install.Unlock()
	began := time.Now()
	var need []agentproto.ProgramEntry
	verified := map[string]agentproto.ProgramEntry{}
	for _, e := range entries {
		if !validName(e.Name) {
			return m.setError(ctx, "program name %q is not a plain file name", e.Name)
		}
		m.mu.Lock()
		have := m.held[e.Name]
		m.mu.Unlock()
		if have != "" && strings.EqualFold(have, e.SHA256) {
			verified[e.Name] = e
			continue
		}
		need = append(need, e)
	}
	if len(need) > 0 {
		var total uint64
		for _, e := range need {
			if e.Bytes > 0 {
				total += uint64(e.Bytes)
			}
		}
		m.mu.Lock()
		m.phase, m.curCount, m.waitingFor = phaseWaitIdle, len(need), int64(total)
		m.mu.Unlock()
		if waitIdle != nil && !waitIdle(ctx) {
			return ctx.Err()
		}
		if m.cfg.DiskFree != nil {
			free, err := m.cfg.DiskFree(m.Dir())
			if err != nil {
				return m.setError(ctx, "cannot read free space of %s: %v", m.Dir(), err)
			}
			if free < total {
				return m.setError(ctx, "not enough free space in %s: need %d MiB, have %d MiB", m.Dir(), mibUp(int64(total)), free>>20)
			}
		}
		for i, e := range need {
			m.mu.Lock()
			m.phase, m.cur, m.curIdx, m.total = phaseDownload, e.Name, i+1, e.Bytes
			m.mu.Unlock()
			if err := m.fetch(ctx, e); err != nil {
				if ctx.Err() != nil {
					// Cancelled by the caller (a registration again replaces
					// this Sync, or the agent stops): not a fault of the
					// programs, and the next Sync starts at once.
					m.log.Debug("program download cancelled", "name", e.Name, "err", err)
					return ctx.Err()
				}
				return m.setError(ctx, "%s: %v", e.Name, err)
			}
			verified[e.Name] = e
		}
	}
	// Files the answer does not name are not used.
	m.mu.Lock()
	if err := ctx.Err(); err != nil { // as in setError
		m.mu.Unlock()
		return err
	}
	m.verified = verified
	m.mu.Unlock()
	if m.cfg.MissingLibs != nil {
		m.setPhase(phaseLibs)
		var problems []string
		for _, name := range m.cfg.LibChecked {
			p, ok := m.Path(name)
			if !ok {
				continue
			}
			miss, err := m.cfg.MissingLibs(p)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", name, err))
				continue
			}
			if len(miss) > 0 {
				problems = append(problems, fmt.Sprintf("%s needs %s", name, strings.Join(miss, ", ")))
			}
		}
		if len(problems) > 0 {
			return m.setError(ctx, "missing libraries: %s", strings.Join(problems, "; "))
		}
	}
	m.mu.Lock()
	if err := ctx.Err(); err != nil { // as in setError
		m.mu.Unlock()
		return err
	}
	m.ready, m.errMsg = true, ""
	m.mu.Unlock()
	var fetched int64
	for _, e := range need {
		fetched += e.Bytes
	}
	m.log.Info("programs downloaded and verified", "count", len(verified), "downloaded", len(need), "bytes", fetched,
		"seconds", math.Round(time.Since(began).Seconds()*10)/10)
	return nil
}

func (m *Manager) fetch(ctx context.Context, e agentproto.ProgramEntry) error {
	var last error
	for attempt := 1; attempt <= m.cfg.Retries; attempt++ {
		if attempt > 1 {
			m.mu.Lock()
			m.phase, m.attempt = phaseRetry, attempt
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(m.cfg.RetryWait):
			}
		}
		m.mu.Lock()
		m.phase, m.attempt = phaseDownload, attempt
		m.mu.Unlock()
		m.got.Store(0)
		last = m.fetchOnce(ctx, e)
		if last == nil {
			// A retry that worked takes its own attempt message back: the
			// next file and the library check must not show it.
			m.mu.Lock()
			if ctx.Err() == nil && strings.HasPrefix(m.errMsg, e.Name+": attempt ") { // as in setError
				m.errMsg = ""
			}
			m.mu.Unlock()
			return nil
		}
		if ctx.Err() != nil {
			return last // cancelled: Sync says so, at debug level
		}
		m.log.Warn("program download failed", "name", e.Name, "attempt", attempt, "of", m.cfg.Retries, "err", last)
		if attempt < m.cfg.Retries {
			// Reported at once, not only after the last attempt: a node
			// whose downloads keep failing says so within one attempt.
			m.mu.Lock()
			if ctx.Err() == nil { // as in setError
				m.errMsg = fmt.Sprintf("%s: attempt %d of %d failed: %v; trying again", e.Name, attempt, m.cfg.Retries, last)
			}
			m.mu.Unlock()
		}
	}
	return fmt.Errorf("failed %d times: %w", m.cfg.Retries, last)
}

func (m *Manager) fetchOnce(ctx context.Context, e agentproto.ProgramEntry) error {
	if !strings.HasPrefix(e.Path, "/") {
		return fmt.Errorf("path %q is not relative to Potluck's address", e.Path)
	}
	// The idle timer cancels this attempt when nothing arrives for
	// IdleTimeout: from the request until the headers, and between any two
	// reads of the body. The client's overall timeout stays the outer cap.
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := m.cfg.IdleTimeout
	var stalled atomic.Bool
	timer := time.AfterFunc(idle, func() { stalled.Store(true); cancel() })
	defer timer.Stop()
	stallErr := func(err error) error {
		if stalled.Load() && ctx.Err() == nil {
			return fmt.Errorf("stalled: nothing received for %s after %d of %d MiB (%v)", idle, m.got.Load()>>20, mibUp(e.Bytes), err)
		}
		return err
	}
	req, err := http.NewRequestWithContext(actx, http.MethodGet, m.cfg.BaseURL+e.Path, nil)
	if err != nil {
		return err
	}
	resp, err := m.cfg.Client.Do(req)
	if err != nil {
		return stallErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if m.cfg.DiskFree != nil && resp.ContentLength > 0 {
		if free, err := m.cfg.DiskFree(m.Dir()); err == nil && free < uint64(resp.ContentLength) {
			return fmt.Errorf("not enough free space: need %d MiB, have %d MiB", mibUp(resp.ContentLength), free>>20)
		}
	}
	final := filepath.Join(m.Dir(), e.Name)
	part := fmt.Sprintf("%s.%d-%d.part", final, os.Getpid(), m.parts.Add(1))
	// progfile: the file is started later, so no forked child may inherit it
	// open for writing.
	f, err := progfile.Create(part, os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h, progress{m: m, timer: timer, idle: idle}), resp.Body)
	if err = f.Finish(err); err != nil {
		os.Remove(part)
		return stallErr(err)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		os.Remove(part)
		return fmt.Errorf("short download: %d of %d bytes", n, resp.ContentLength)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, e.SHA256) {
		os.Remove(part)
		return fmt.Errorf("sha256 mismatch: got %s, want %s", sum, e.SHA256)
	}
	if err := os.Chmod(part, 0o755); err != nil {
		os.Remove(part)
		return err
	}
	m.install.Lock()
	defer m.install.Unlock()
	if err := ctx.Err(); err != nil { // replaced meanwhile: good bytes, but maybe of an older answer
		os.Remove(part)
		return err
	}
	if err := os.Rename(part, final); err != nil {
		os.Remove(part)
		return err
	}
	m.mu.Lock()
	m.held[e.Name] = sum
	m.mu.Unlock()
	return nil
}

// progress counts the bytes of the current download for Status and restarts
// the idle timer on every write.
type progress struct {
	m     *Manager
	timer *time.Timer
	idle  time.Duration
}

func (p progress) Write(b []byte) (int, error) {
	if len(b) > 0 {
		p.m.got.Add(int64(len(b)))
		p.timer.Reset(p.idle)
	}
	return len(b), nil
}

// EnginesDir is the folder of the engine sets under the program root
// (agent contract 6.17, package enginesets); it is not a release folder and
// DeleteOldReleases leaves it alone.
const EnginesDir = "engines"

// DeleteOldReleases removes every release folder other than the current one,
// only when the current set is verified and no launch exists.
func (m *Manager) DeleteOldReleases(launchExists bool) []string {
	if launchExists || !m.Ready() {
		return nil
	}
	ents, err := os.ReadDir(m.cfg.Root)
	if err != nil {
		return nil
	}
	var removed []string
	for _, e := range ents {
		if !e.IsDir() || e.Name() == m.cfg.Release || e.Name() == EnginesDir {
			continue
		}
		if os.RemoveAll(filepath.Join(m.cfg.Root, e.Name())) == nil {
			removed = append(removed, e.Name())
		}
	}
	return removed
}
