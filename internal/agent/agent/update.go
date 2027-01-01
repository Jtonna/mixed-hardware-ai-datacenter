package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/progfile"
)

// ErrUpdateNotRepeated is returned by SelfUpdater.Update for a release and
// sha256 it has already installed or found wrong: the same binary is not
// downloaded and started again.
var ErrUpdateNotRepeated = errors.New("this agent binary was tried before and is not tried again")

// SelfUpdater replaces the agent binary and restarts it (bare metal and
// RAM-only, 5.4): download the agent of GET /api/pool/release for this
// OS and architecture, check its sha256 and the release it reports, rename
// it over the running binary, then call Restart (exec of the new binary with
// the same arguments).
//
// One release and sha256 is tried once. The attempt is written to
// AttemptPath before the restart, so the restarted agent (which is refused
// again when the binary is stamped with another release than its name says)
// does not download and exec the same binary every 60 s. A binary that could
// not be asked for its release (a timeout, a failed start) is not recorded:
// it is tried again, ever less often (CheckBackoff).
type SelfUpdater struct {
	Base    string // http://<potluck>
	HTTP    *http.Client
	Exe     string // path of the running binary
	Restart func(exe string) error
	// Version asks a binary for its release ("<exe> version"). Nil skips the
	// check.
	Version func(ctx context.Context, exe string) (string, error)
	// Failed holds back the next download after a failed Version. Nil: the
	// next Update downloads again at once.
	Failed *CheckBackoff
	// Busy reports a launch that runs or stops; the binary is never replaced
	// then (5.4: an agent waits for the launch to end).
	Busy func() bool
	// AttemptPath holds "<release> <sha256>" of the last attempt; default
	// Exe + ".update-attempt".
	AttemptPath string
	Logger      *slog.Logger
	// IdleTimeout ends the release read or the download when nothing has
	// arrived for this long: from each request until its headers, and
	// between any two reads of the body. Default 60 s. The HTTP client's
	// own timeout stays the outer cap.
	IdleTimeout time.Duration
	// WhenIdle runs f while no launch exists and none can start, and
	// reports whether it ran f (launch.Manager.WhenIdle). The install and
	// the restart run inside it, so a launch that arrives meanwhile waits
	// and then meets the new agent; a model is never stopped for an update.
	// Nil: the Busy check alone.
	WhenIdle func(f func()) bool
	// IdleEvery is how often a re-fetched, checked binary looks again for
	// an idle node while a launch exists; default 5 s.
	IdleEvery time.Duration
	// BeforeInstall runs once the binary is checked and the node is idle,
	// before the install: the agent marks itself not ready and tells
	// Potluck, so nothing is placed on it across the restart. The returned
	// undo makes it ready again when the install does not happen (a launch
	// came first, the rename or the restart failed). Nil: nothing.
	BeforeInstall func(ctx context.Context) (undo func(why error))
}

// CheckBackoff remembers, in memory only, the build whose version check
// failed last. It is not downloaded again for 1 minute, then 2, 4 and so on
// up to 1 hour. Another build, or a check that worked, starts afresh. It has
// no lock: the agent runs one update at a time.
type CheckBackoff struct {
	Now   func() time.Time // nil: time.Now
	build string           // "<release> <sha256>"
	wait  time.Duration
	until time.Time
}

func (b *CheckBackoff) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// left is how long build is still held back; 0: it may be tried.
func (b *CheckBackoff) left(build string) time.Duration {
	if b == nil || b.build != build {
		return 0
	}
	return max(b.until.Sub(b.now()), 0)
}

// checked notes the result of build's version check.
func (b *CheckBackoff) checked(build string, err error) {
	if b == nil {
		return
	}
	if err == nil {
		b.build = ""
		return
	}
	if b.build != build {
		b.build, b.wait = build, 0
	}
	b.wait = min(max(2*b.wait, time.Minute), time.Hour)
	b.until = b.now().Add(b.wait)
}

// errLaunchExists: the binary is ready, but a launch exists.
var errLaunchExists = errors.New("a launch exists; the update waits for it to end")

// idleReader resets the idle timer on every read that returns bytes, and
// counts them for the stall message.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
	n     int64
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.n += int64(n)
		i.timer.Reset(i.idle)
	}
	return n, err
}

// stallErr names a stall when the idle timer ended the request, else
// returns err as it is.
func stallErr(err error, stalled func() bool, idle time.Duration, got, total int64) error {
	if err == nil || !stalled() {
		return err
	}
	if total > 0 {
		return fmt.Errorf("stalled: nothing received for %s after %d of %d bytes (%w)", idle, got, total, err)
	}
	return fmt.Errorf("stalled: nothing received for %s after %d bytes (%w)", idle, got, err)
}

// ExecVersion runs "<exe> version".
func ExecVersion(ctx context.Context, exe string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "version").Output()
	return strings.TrimSpace(string(out)), err
}

func (u SelfUpdater) attemptPath() string {
	if u.AttemptPath != "" {
		return u.AttemptPath
	}
	return u.Exe + ".update-attempt"
}

// Update implements Updater.
// A launch at install time ends it: the registration is tried again and
// asks again.
func (u SelfUpdater) Update(ctx context.Context, required string) error {
	return u.update(ctx, required, "", false)
}

// Refetch implements Refetcher: when the running binary's sha256 is not
// want (the agent binary Potluck serves for this release, from the
// registration answer), it installs the served one as Update does, under
// the same once-per-(release, sha256) attempt file. The served sha256 must
// be want; nothing is fetched otherwise. It runs beside the heartbeats: a
// checked binary waits for an idle node (no launch) before it is installed
// and started, looking every IdleEvery, until ctx ends.
func (u SelfUpdater) Refetch(ctx context.Context, release, want string) error {
	f, err := os.Open(u.Exe)
	if err != nil {
		return fmt.Errorf("read own binary: %w", err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return fmt.Errorf("read own binary: %w", err)
	}
	if strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want) {
		return nil
	}
	return u.update(ctx, release, want, true)
}

func (u SelfUpdater) update(ctx context.Context, required, wantSHA string, wait bool) error {
	idle := u.IdleTimeout
	if idle <= 0 {
		idle = 60 * time.Second
	}
	// One idle timer for both requests: it cancels ictx when nothing has
	// arrived for idle, and every read that returns bytes resets it.
	ictx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalledFlag atomicBool
	timer := time.AfterFunc(idle, func() { stalledFlag.set(); cancel() })
	defer timer.Stop()
	stalled := stalledFlag.get

	req, _ := http.NewRequestWithContext(ictx, http.MethodGet, u.Base+"/api/pool/release", nil)
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("release answer: %w", stallErr(err, stalled, idle, 0, 0))
	}
	var info struct {
		Release string `json:"release"`
		Agents  map[string]struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"agents"`
	}
	ir := &idleReader{r: resp.Body, timer: timer, idle: idle}
	timer.Reset(idle)
	err = json.NewDecoder(ir).Decode(&info)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("release answer: %w", stallErr(err, stalled, idle, ir.n, 0))
	}
	if required != "" && info.Release != required {
		return fmt.Errorf("Potluck serves %s, registration asked for %s", info.Release, required)
	}
	bin, ok := info.Agents[runtime.GOOS+"-"+runtime.GOARCH]
	if !ok || !strings.HasPrefix(bin.Path, "/") {
		return fmt.Errorf("no agent for %s-%s in release %s", runtime.GOOS, runtime.GOARCH, info.Release)
	}
	if wantSHA != "" && !strings.EqualFold(bin.SHA256, wantSHA) {
		return fmt.Errorf("Potluck serves agent sha256 %s, the registration named %s; not fetched", bin.SHA256, wantSHA)
	}
	attempt := info.Release + " " + strings.ToLower(bin.SHA256)
	if b, err := os.ReadFile(u.attemptPath()); err == nil && strings.TrimSpace(string(b)) == attempt {
		return fmt.Errorf("%w: release %s, sha256 %s", ErrUpdateNotRepeated, info.Release, bin.SHA256)
	}
	if left := u.Failed.left(attempt); left > 0 {
		return fmt.Errorf("the agent binary of release %s could not be asked for its release; not downloaded again for %s", info.Release, left.Round(time.Second))
	}
	timer.Reset(idle)
	req, _ = http.NewRequestWithContext(ictx, http.MethodGet, u.Base+bin.Path, nil)
	resp, err = u.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", stallErr(err, stalled, idle, 0, 0))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	part := u.Exe + ".part"
	// progfile: the file is started later, so no forked child may inherit it
	// open for writing.
	f, err := progfile.Create(part, os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	body := &idleReader{r: resp.Body, timer: timer, idle: idle}
	timer.Reset(idle)
	_, err = io.Copy(io.MultiWriter(f, h), body)
	if err = f.Finish(err); err != nil {
		os.Remove(part)
		return fmt.Errorf("download: %w", stallErr(err, stalled, idle, body.n, resp.ContentLength))
	}
	timer.Stop()
	if sum := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(sum, bin.SHA256) {
		os.Remove(part)
		return fmt.Errorf("agent sha256 mismatch: got %s, want %s", sum, bin.SHA256)
	}
	// From here the binary is the one Potluck serves for this release: what
	// happens with it is remembered, whatever it is. The record is written
	// only when something is tried (a binary that reports another release,
	// or the install), never while the binary waits for an idle node: a stop
	// or a crash during that wait must not refuse this build for good.
	record := func() error {
		if err := os.WriteFile(u.attemptPath(), []byte(attempt+"\n"), 0o644); err != nil {
			os.Remove(part)
			return fmt.Errorf("cannot record the update attempt, so no update: %w", err)
		}
		return nil
	}
	if u.Version != nil {
		got, err := u.Version(ctx, part)
		u.Failed.checked(attempt, err)
		if err != nil {
			// May say something about this moment on the node, not about the
			// build: not recorded, so a later registration tries it again.
			os.Remove(part)
			return fmt.Errorf("the agent binary of release %s could not be asked for its release: %w; not installed", info.Release, err)
		}
		if got != info.Release {
			os.Remove(part)
			if rerr := record(); rerr != nil {
				return rerr
			}
			return fmt.Errorf("the agent binary of release %s reports release %q; not installed", info.Release, got)
		}
	}
	// Only the complete, checked file is ever renamed and started.
	install := func() error {
		if u.Busy != nil && u.Busy() {
			return errLaunchExists
		}
		if err := record(); err != nil {
			return err
		}
		if err := os.Rename(part, u.Exe); err != nil {
			os.Remove(part)
			os.Remove(u.attemptPath())
			return fmt.Errorf("install: %w", err)
		}
		if u.Logger != nil {
			u.Logger.Info("agent binary replaced; restarting", "release", info.Release, "sha256", bin.SHA256)
		}
		if u.Restart == nil {
			return nil
		}
		return u.Restart(u.Exe)
	}
	every := u.IdleEvery
	if every <= 0 {
		every = 5 * time.Second
	}
	said := false
	for {
		err := errLaunchExists
		// Not ready only once the node is idle: never for the length of a
		// model's run.
		if u.Busy == nil || !u.Busy() {
			undo := func(error) {}
			if u.BeforeInstall != nil && wait { // Update runs while refused: nothing is placed then
				undo = u.BeforeInstall(ctx)
			}
			if u.WhenIdle == nil {
				err = install()
			} else {
				u.WhenIdle(func() { err = install() })
			}
			if err != nil {
				undo(err) // the restart did not happen: ready again
			}
		}
		if !errors.Is(err, errLaunchExists) {
			return err
		}
		if !wait {
			os.Remove(part) // nothing was tried; update after the launch
			return err
		}
		if !said && u.Logger != nil {
			said = true
			u.Logger.Info("agent binary downloaded and checked; the restart waits for the launch to end", "release", info.Release, "sha256", bin.SHA256)
		}
		if !sleep(ctx, every) {
			os.Remove(part) // nothing was tried
			return fmt.Errorf("%w; stopped waiting: %v", err, ctx.Err())
		}
	}
}

// DockerUpdater exits with code 75: a container cannot durably replace its
// own binary; the setup script or a pull of the new tag replaces the image.
type DockerUpdater struct {
	Exit func(code int)
}

// Update implements Updater.
func (d DockerUpdater) Update(ctx context.Context, required string) error {
	d.Exit(agentproto.ExitCodeDockerUpdate)
	return nil
}

// atomicBool is set once by the idle timer and read after a request failed.
type atomicBool struct{ v atomic.Bool }

func (b *atomicBool) set()      { b.v.Store(true) }
func (b *atomicBool) get() bool { return b.v.Load() }
