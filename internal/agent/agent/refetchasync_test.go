package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// blockingRefetcher's Refetch waits until release is closed (or ctx ends),
// like a stalled or slow agent download, and counts how many run at once.
type blockingRefetcher struct {
	fakeUpdater
	release chan struct{}
	mu      sync.Mutex
	calls   int
	running int
	most    int
}

func (u *blockingRefetcher) Refetch(ctx context.Context, release, sha string) error {
	u.mu.Lock()
	u.calls++
	u.running++
	if u.running > u.most {
		u.most = u.running
	}
	u.mu.Unlock()
	defer func() { u.mu.Lock(); u.running--; u.mu.Unlock() }()
	select {
	case <-u.release:
	case <-ctx.Done():
	}
	return nil
}

func (u *blockingRefetcher) stats() (calls, running, most int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls, u.running, u.most
}

// The re-fetch of another build of the running release (5.4) runs beside the
// heartbeats, not before them: while the download stalls or crawls, the node
// keeps sending heartbeats, so Potluck never marks it lost. A registration
// again (410) while it still runs does not start a second one.
func TestRefetchDoesNotHoldTheHeartbeats(t *testing.T) {
	e := newTenv(t)
	ru := &blockingRefetcher{release: make(chan struct{})}
	e.a.deps.Updater = ru
	e.pl.set(func() {
		old := e.pl.answer
		e.pl.answer = func(req agentproto.RegisterRequest) agentproto.RegisterAnswer {
			a := old(req)
			a.AgentSHA256 = "ab12"
			return a
		}
	})
	e.start()
	agenttest.Eventually(t, 5*time.Second, "the re-fetch runs", func() bool { c, _, _ := ru.stats(); return c >= 1 })
	beats := e.pl.nBeats()
	agenttest.Eventually(t, 5*time.Second, "heartbeats while the re-fetch runs", func() bool { return e.pl.nBeats() >= beats+5 })

	// Potluck restarts (410): the agent registers again while the first
	// re-fetch still runs; no second one starts beside it.
	regs := e.pl.nRegisters()
	e.pl.set(func() { e.pl.hbStatus = 410 })
	agenttest.Eventually(t, 5*time.Second, "registered again", func() bool { return e.pl.nRegisters() > regs })
	e.pl.set(func() { e.pl.hbStatus = 200 })
	beats = e.pl.nBeats()
	agenttest.Eventually(t, 5*time.Second, "heartbeats after the registration", func() bool { return e.pl.nBeats() >= beats+5 })
	if _, _, most := ru.stats(); most != 1 {
		t.Fatalf("%d re-fetches ran at once, want 1", most)
	}
	close(ru.release)
	agenttest.Eventually(t, 5*time.Second, "the re-fetch ended", func() bool { _, r, _ := ru.stats(); return r == 0 })
}

// releaseServer serves a release answer and the agent binary body; cut
// closes the connection after half of it.
func releaseServer(t *testing.T, body []byte, cut bool) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/pool/release" {
			fmt.Fprintf(w, `{"release":"0.1.9","agents":{"%s":{"path":"/bin/agent","sha256":"%s"}}}`, goosArch(), shaOf(body))
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if cut {
			w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A re-fetched, checked binary is installed and started only on an idle
// node: while a launch exists it waits (the model is not stopped), and the
// restart follows once the launch has ended. Update (the refusal path)
// does not wait.
func TestRefetchRestartWaitsForAnIdleNode(t *testing.T) {
	body := []byte(strings.Repeat("B", 1<<16))
	srv := releaseServer(t, body, false)
	dir := t.TempDir()
	exe := filepath.Join(dir, "potluck-agent")
	os.WriteFile(exe, []byte("AGENT 0.1.9 BUILD 1"), 0o755)
	var mu sync.Mutex
	launch, restarts, looks := true, 0, 0
	u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
		IdleEvery: 20 * time.Millisecond,
		Restart: func(string) error {
			mu.Lock()
			defer mu.Unlock()
			if launch {
				t.Error("restarted while a launch exists")
			}
			restarts++
			return nil
		},
		WhenIdle: func(f func()) bool {
			mu.Lock()
			looks++
			busy := launch
			mu.Unlock()
			if busy {
				return false
			}
			f()
			return true
		}}
	done := make(chan error, 1)
	go func() { done <- u.Refetch(context.Background(), "0.1.9", shaOf(body)) }()
	agenttest.Eventually(t, 5*time.Second, "waits for the launch", func() bool { mu.Lock(); defer mu.Unlock(); return looks >= 3 })
	if b, _ := os.ReadFile(exe); string(b) != "AGENT 0.1.9 BUILD 1" {
		t.Fatalf("installed during a launch: %q", b)
	}
	mu.Lock()
	launch = false
	mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no restart after the launch ended")
	}
	if b, _ := os.ReadFile(exe); string(b) != string(body) || restarts != 1 {
		t.Fatalf("restarts %d, binary %d bytes", restarts, len(b))
	}

	// Update does not wait: a launch ends it at once, nothing installed.
	os.WriteFile(exe, []byte("AGENT 0.1.8"), 0o755)
	os.Remove(u.AttemptPath)
	mu.Lock()
	launch = true
	mu.Unlock()
	if err := u.Update(context.Background(), "0.1.9"); err == nil || !strings.Contains(err.Error(), "a launch exists") {
		t.Fatalf("update during a launch: %v", err)
	}
	if _, err := os.Stat(exe + ".part"); err == nil {
		t.Error("a .part file is left")
	}
}

// The agent stops while the checked binary waits for an idle node: nothing
// is installed, the .part file goes, and the attempt is not counted (the
// next agent start tries again).
func TestRefetchWaitEndsWithTheAgent(t *testing.T) {
	body := []byte(strings.Repeat("C", 1<<16))
	srv := releaseServer(t, body, false)
	dir := t.TempDir()
	exe := filepath.Join(dir, "potluck-agent")
	os.WriteFile(exe, []byte("AGENT 0.1.9 BUILD 1"), 0o755)
	u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
		IdleEvery: 20 * time.Millisecond, Restart: func(string) error { t.Error("restarted"); return nil },
		WhenIdle: func(func()) bool { return false }}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := u.Refetch(ctx, "0.1.9", shaOf(body)); err == nil || !strings.Contains(err.Error(), "stopped waiting") {
		t.Fatalf("err %v", err)
	}
	for _, p := range []string{exe + ".part", u.AttemptPath} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s is left", p)
		}
	}
	if b, _ := os.ReadFile(exe); string(b) != "AGENT 0.1.9 BUILD 1" {
		t.Errorf("the binary changed: %q", b)
	}
}

// A download cut in the middle is never installed or started.
func TestRefetchCutDownloadIsNotStarted(t *testing.T) {
	body := []byte(strings.Repeat("D", 1<<16))
	srv := releaseServer(t, body, true)
	dir := t.TempDir()
	exe := filepath.Join(dir, "potluck-agent")
	os.WriteFile(exe, []byte("AGENT 0.1.9 BUILD 1"), 0o755)
	u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
		Restart: func(string) error { t.Error("restarted"); return nil }, WhenIdle: func(f func()) bool { f(); return true }}
	if err := u.Refetch(context.Background(), "0.1.9", shaOf(body)); err == nil || !strings.Contains(err.Error(), "download") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(exe + ".part"); err == nil {
		t.Error("a .part file is left")
	}
	if b, _ := os.ReadFile(exe); string(b) != "AGENT 0.1.9 BUILD 1" {
		t.Errorf("the binary changed: %q", b)
	}
}

// S4-2: the agent stops or crashes while the checked binary waits for an
// idle node, before its cleanup can run. The next agent start must try the
// same (release, sha256) again: nothing was tried, so no attempt record
// may exist during the wait.
func TestRefetchCrashDuringTheWaitIsTriedAgain(t *testing.T) {
	body := []byte(strings.Repeat("E", 1<<16))
	srv := releaseServer(t, body, false)
	dir := t.TempDir()
	exe := filepath.Join(dir, "potluck-agent")
	os.WriteFile(exe, []byte("AGENT 0.1.9 BUILD 1"), 0o755)
	attempt := filepath.Join(dir, "attempt")
	var looks atomic.Int32
	first := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: attempt, IdleEvery: time.Hour,
		Restart:  func(string) error { t.Error("the first process restarted"); return nil },
		WhenIdle: func(func()) bool { looks.Add(1); return false }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { first.Refetch(ctx, "0.1.9", shaOf(body)); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	agenttest.Eventually(t, 5*time.Second, "the checked binary waits", func() bool { return looks.Load() >= 1 })
	if _, err := os.Stat(attempt); err == nil {
		t.Fatal("the attempt record exists while nothing was tried: a crash now refuses this build for good")
	}
	// The process is gone without its cleanup; the next start tries again.
	restarts := 0
	next := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: attempt,
		Restart:  func(string) error { restarts++; return nil },
		WhenIdle: func(f func()) bool { f(); return true }}
	if err := next.Refetch(context.Background(), "0.1.9", shaOf(body)); err != nil || restarts != 1 {
		t.Fatalf("the next start: %v, %d restarts", err, restarts)
	}
	if b, _ := os.ReadFile(exe); string(b) != string(body) {
		t.Fatal("not installed")
	}
}

// S4-1 (D): before the restart the node is marked not ready and Potluck is
// told at once by a heartbeat; programs_error is untouched; a launch placed
// before Potluck saw it is refused reading_devices (planned again on every
// path); if the restart does not happen the node is ready again.
func TestPrepareRestartMarksNotReadyAndRefusesLaunches(t *testing.T) {
	e := newTenv(t)
	e.start()
	e.waitReady()
	if hb := e.pl.lastBeat(); !hb.ProgramsReady {
		t.Fatal("not ready before")
	}
	beats := e.pl.nBeats()
	undo := e.a.PrepareRestart(context.Background())
	if e.pl.nBeats() <= beats {
		t.Fatal("no heartbeat was sent before PrepareRestart returned")
	}
	// A "ready" beat built just before the flag was set may arrive after the
	// "not ready" one, so look at every beat since, not only the last.
	e.pl.mu.Lock()
	since := slices.Clone(e.pl.beats[beats:])
	e.pl.mu.Unlock()
	if !slices.ContainsFunc(since, func(hb agentproto.Heartbeat) bool {
		return !hb.ProgramsReady && hb.ProgramsStatus == "restarting for an update" && hb.ProgramsError == nil
	}) {
		for _, hb := range since {
			t.Logf("heartbeat %v %q %v", hb.ProgramsReady, hb.ProgramsStatus, hb.ProgramsError)
		}
		t.Fatal("no not-ready heartbeat was sent")
	}
	w := e.do("POST", "/launch", launchReq("ln-r"), fromPotluck)
	var ref agentproto.LaunchRefusal
	json.Unmarshal(w.Body.Bytes(), &ref)
	if w.Code != 409 || ref.Reason != agentproto.ReasonReadingDevices || !strings.Contains(ref.Message, "restarting for an update") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	undo(errors.New("install: rename failed"))
	agenttest.Eventually(t, 5*time.Second, "ready again", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsReady && hb.ProgramsStatus == ""
	})
	if w := e.do("POST", "/launch", launchReq("ln-r2"), fromPotluck); w.Code != 202 {
		t.Fatalf("after the undo: %d %s", w.Code, w.Body.String())
	}
}

// S4-1 (D) in the updater: the not-ready step runs only with an idle node
// (never while a launch exists), is undone when a launch slips in or the
// restart fails, and is kept when the restart goes ahead.
func TestBeforeInstallOnlyOnAnIdleNodeAndUndone(t *testing.T) {
	body := []byte(strings.Repeat("F", 1<<16))
	srv := releaseServer(t, body, false)
	dir := t.TempDir()
	exe := filepath.Join(dir, "potluck-agent")
	var mu sync.Mutex
	busy, slipIn := true, true
	var log []string
	add := func(s string) { mu.Lock(); log = append(log, s); mu.Unlock() }
	restartErr := errors.New("exec: permission denied")
	u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"), IdleEvery: 20 * time.Millisecond,
		Busy: func() bool { mu.Lock(); defer mu.Unlock(); return busy },
		WhenIdle: func(f func()) bool {
			mu.Lock()
			s := slipIn
			slipIn = false
			mu.Unlock()
			if s { // a launch arrived between the not-ready mark and the install
				add("slip")
				return false
			}
			f()
			return true
		},
		BeforeInstall: func(context.Context) func(error) {
			add("notready")
			return func(why error) { add("ready:" + why.Error()) }
		},
		Restart: func(string) error { add("restart"); return restartErr }}
	os.WriteFile(exe, []byte("AGENT 0.1.9 BUILD 1"), 0o755)
	done := make(chan error, 1)
	go func() { done <- u.Refetch(context.Background(), "0.1.9", shaOf(body)) }()
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	if len(log) != 0 {
		t.Errorf("marked not ready while a launch exists: %v", log)
	}
	busy = false
	mu.Unlock()
	if err := <-done; !errors.Is(err, restartErr) {
		t.Fatalf("err %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"notready", "slip", "ready:" + errLaunchExists.Error(), "notready", "restart", "ready:" + restartErr.Error()}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("steps %v\nwant  %v", log, want)
	}
}
