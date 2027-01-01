package launch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// slowOpens stands in for the model share (#74): a file named in delay
// opens after that long; one named in hang never answers until released.
type slowOpens struct {
	mu      sync.Mutex
	delay   map[string]time.Duration
	hang    map[string]bool
	release chan struct{}
	opens   map[string]int
}

func newSlowOpens() *slowOpens {
	return &slowOpens{delay: map[string]time.Duration{}, hang: map[string]bool{}, release: make(chan struct{}), opens: map[string]int{}}
}

func (s *slowOpens) open(path string) (io.ReadCloser, error) {
	base := filepath.Base(path)
	s.mu.Lock()
	s.opens[base]++
	d, h := s.delay[base], s.hang[base]
	s.mu.Unlock()
	if h {
		<-s.release
	}
	time.Sleep(d)
	return os.Open(path)
}

func (s *slowOpens) count(base string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.opens[base] }

// modelEnv is a manager with a model file, m.gguf, and a known device that
// shares system memory.
func modelEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, true)
	e.device = &agentproto.Device{Name: "Vulkan0", Backend: "vulkan", TotalMiB: 14000, FreeMiB: 12000, SharesSystemMemory: true}
	e.m = e.newManager()
	os.WriteFile(filepath.Join(e.cfg.ModelDir, "m.gguf"), make([]byte, 4096), 0o644)
	return e
}

// modelReq is an ordinary launch that names m.gguf.
func modelReq(id string) agentproto.LaunchRequest {
	r := launchReq(id)
	r.MinMemAvailableMiB = 1000
	r.Generic.Files = []string{"m.gguf"}
	return r
}

func slowEnv(t *testing.T, s *slowOpens, files ...string) *env {
	t.Helper()
	e := modelEnv(t)
	for _, f := range files {
		os.WriteFile(filepath.Join(e.cfg.ModelDir, f), make([]byte, 16), 0o644)
	}
	e.openModel = s.open
	e.m = e.newManager()
	return e
}

// The limit for a launch's model file check is 20 s in total (#74): well
// inside the 30 s Potluck waits for POST /launch.
func TestModelOpenLimitIsTwentySeconds(t *testing.T) {
	if m := New(Config{}, Deps{}); m.cfg.ModelOpenLimit != 20*time.Second {
		t.Fatalf("default %v", m.cfg.ModelOpenLimit)
	}
}

// A cold share whose open answers late but inside the limit (the 7 s case
// of #74 against the old 5 s, scaled: 300 ms against a 600 ms limit): the
// launch is accepted after one open.
func TestModelFileThatOpensLateIsAccepted(t *testing.T) {
	s := newSlowOpens()
	s.delay["m.gguf"] = 300 * time.Millisecond
	e := slowEnv(t, s)
	e.cfg.ModelOpenLimit = 600 * time.Millisecond
	e.m = e.newManager()
	t0 := time.Now()
	_, ref := e.m.Start(context.Background(), modelReq("h1"))
	if ref != nil {
		t.Fatalf("refused after %v: %+v", time.Since(t0).Round(time.Millisecond), ref)
	}
	if d := time.Since(t0); d < 300*time.Millisecond {
		t.Fatalf("answered after %v, before the open did", d)
	}
	if n := s.count("m.gguf"); n != 1 {
		t.Fatalf("%d opens: one open, no retry", n)
	}
}

// A share that never answers: refused with a reason of its own, not
// model_not_found, once the launch's limit is spent. Each later launch
// finds the open older than the limit, leaves it running and opens again,
// up to maxAbandonedOpens left behind; past that a launch is refused at
// once and opens nothing. When the share answers, everything is let go.
func TestModelFileThatNeverOpensIsSlowNotMissing(t *testing.T) {
	s := newSlowOpens()
	s.hang["m.gguf"] = true
	e := slowEnv(t, s)
	e.cfg.ModelOpenLimit = 300 * time.Millisecond
	e.m = e.newManager()
	before := runtime.NumGoroutine()
	for i := range 5 {
		t0 := time.Now()
		_, ref := e.m.Start(context.Background(), modelReq(fmt.Sprintf("h%d", i)))
		d := time.Since(t0)
		checkRef(t, ref, 503, agentproto.ReasonModelFileSlow)
		if !strings.HasPrefix(ref.Body.Message, "m.gguf: model file slow to open (") {
			t.Fatalf("message %q", ref.Body.Message)
		}
		if i <= maxAbandonedOpens {
			if d < 300*time.Millisecond || d > time.Second {
				t.Fatalf("launch %d answered after %v", i, d)
			}
		} else if d > 100*time.Millisecond || !strings.Contains(ref.Body.Message, "3 earlier opens of it have not answered") {
			t.Fatalf("launch %d after %v: %q (want at once, nothing opened)", i, d, ref.Body.Message)
		}
	}
	if n := s.count("m.gguf"); n != maxAbandonedOpens+1 {
		t.Fatalf("%d opens of the stuck file, want %d", n, maxAbandonedOpens+1)
	}
	if g := runtime.NumGoroutine(); g > before+maxAbandonedOpens+1+2 {
		t.Fatalf("goroutines %d -> %d", before, g)
	}
	close(s.release) // the share answers
	deadline := time.Now().Add(5 * time.Second)
	for {
		if runtime.NumGoroutine() <= before+2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the opens were not let go")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.m.opensMu.Lock()
	open, old := len(e.m.opens), len(e.m.abandoned)
	e.m.opensMu.Unlock()
	if open != 0 || old != 0 {
		t.Fatalf("still counted after they answered: %d in flight, %d old", open, old)
	}
	if _, ref := e.m.Start(context.Background(), modelReq("h9")); ref != nil {
		t.Fatalf("after the share answered: %+v", ref)
	}
}

// A file that does not exist is model_not_found at once, with no wait and
// no retry, also while another file of the launch hangs.
func TestMissingModelFileIsNotFoundAtOnce(t *testing.T) {
	s := newSlowOpens()
	e := slowEnv(t, s)
	r := modelReq("h1")
	r.Generic.Files = []string{"absent.gguf"}
	t0 := time.Now()
	_, ref := e.m.Start(context.Background(), r)
	checkRef(t, ref, 404, agentproto.ReasonModelNotFound)
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("answered after %v", d)
	}
	if n := s.count("absent.gguf"); n != 1 {
		t.Fatalf("%d opens", n)
	}

	// generic: one file hangs, another is missing: the missing one answers
	// at once; the 20 s are the launch's total, shared by all its files.
	s.hang["slow.gguf"] = true
	defer close(s.release)
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	os.WriteFile(filepath.Join(g.cfg.ModelDir, "slow.gguf"), make([]byte, 16), 0o644)
	g.openModel = s.open
	g.m = g.newManager(g.ctr)
	req := engineReq("g1")
	req.Generic.Files = []string{"slow.gguf", "absent2.gguf"}
	t0 = time.Now()
	_, ref = g.m.Start(context.Background(), req)
	checkRef(t, ref, 404, agentproto.ReasonModelNotFound)
	if d := time.Since(t0); d > time.Second || !strings.Contains(ref.Body.Message, "absent2.gguf") {
		t.Fatalf("after %v: %+v", d, ref)
	}
}

// Several slow files share the launch's limit: they are opened together,
// so the check ends by the limit, not by the limit times the file count.
func TestModelFilesShareTheLimit(t *testing.T) {
	s := newSlowOpens()
	s.hang["a.gguf"], s.hang["b.gguf"] = true, true
	defer close(s.release)
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	for _, f := range []string{"a.gguf", "b.gguf"} {
		os.WriteFile(filepath.Join(g.cfg.ModelDir, f), make([]byte, 16), 0o644)
	}
	g.openModel = s.open
	g.cfg.ModelOpenLimit = 300 * time.Millisecond
	g.m = g.newManager(g.ctr)
	req := engineReq("g1")
	req.Generic.Files = []string{"a.gguf", "b.gguf"}
	t0 := time.Now()
	_, ref := g.m.Start(context.Background(), req)
	checkRef(t, ref, 503, agentproto.ReasonModelFileSlow)
	if d := time.Since(t0); d > 550*time.Millisecond {
		t.Fatalf("answered after %v: the limit is the launch's total", d)
	}
	if !strings.Contains(ref.Body.Message, "a.gguf") || !strings.Contains(ref.Body.Message, "b.gguf") {
		t.Fatalf("message %q names each slow file", ref.Body.Message)
	}
}

func checkRef(t *testing.T, ref *Refusal, status int, reason string) {
	t.Helper()
	if ref == nil {
		t.Fatalf("not refused, want %s", reason)
	}
	if ref.Status != status || ref.Body.Reason != reason {
		t.Fatalf("got %d %s (%s), want %d %s", ref.Status, ref.Body.Reason, ref.Body.Message, status, reason)
	}
}

// The limit runs from the start of the check, not from the last file that
// answered: a file that answers late is slow even when another answered.
func TestModelFileLimitRunsFromTheStart(t *testing.T) {
	s := newSlowOpens()
	s.delay["a.gguf"], s.delay["b.gguf"] = 500*time.Millisecond, 1100*time.Millisecond
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	for _, f := range []string{"a.gguf", "b.gguf"} {
		os.WriteFile(filepath.Join(g.cfg.ModelDir, f), make([]byte, 16), 0o644)
	}
	g.openModel = s.open
	g.cfg.ModelOpenLimit = 800 * time.Millisecond
	g.m = g.newManager(g.ctr)
	req := engineReq("g1")
	req.Generic.Files = []string{"a.gguf", "b.gguf"}
	_, ref := g.m.Start(context.Background(), req)
	checkRef(t, ref, 503, agentproto.ReasonModelFileSlow)
	if !strings.HasPrefix(ref.Body.Message, "b.gguf: ") {
		t.Fatalf("message %q names only the late file", ref.Body.Message)
	}
}

// The check's time with the defaults: 20 s, but never later than 20 s after
// Start's entry (28 s budget less the 5 s worker probes and the 3 s port
// retry after it); zero or less when nothing is left.
func TestModelCheckLimitDefaults(t *testing.T) {
	m := New(Config{}, Deps{})
	if m.cfg.StartBudget != 28*time.Second {
		t.Fatalf("budget %v", m.cfg.StartBudget)
	}
	now := time.Now()
	for _, c := range []struct {
		waited, want time.Duration
	}{{0, 20 * time.Second}, {8 * time.Second, 17 * time.Second}, {19500 * time.Millisecond, 5500 * time.Millisecond}, {40 * time.Second, -15 * time.Second}} {
		if got := m.modelCheckLimit(now.Add(-c.waited), now); got != c.want {
			t.Fatalf("after %v waited: %v, want %v", c.waited, got, c.want)
		}
	}
	// the worst case after the check still answers inside Potluck's 30 s
	if worst := 20*time.Second + m.cfg.PortRetry; worst > m.cfg.StartBudget || m.cfg.StartBudget+2*time.Second > 30*time.Second {
		t.Fatalf("worst case %v, budget %v", worst, m.cfg.StartBudget)
	}
}

// The worst case end to end, on a scaled budget (1.2 s for the 28 s): a
// device read Start waits for, the model check and a port that frees late.
// The answer comes inside the budget whether the file answers in time
// (accepted) or not (model_file_slow); the device wait shortens the check,
// the port retry keeps its time.
func TestWorstCaseLaunchAnswersInsideTheBudget(t *testing.T) {
	for _, c := range []struct {
		name  string
		delay time.Duration // the model file's open
		want  string        // refusal reason, "" accepted
	}{{"file in time", 150 * time.Millisecond, ""}, {"file too slow", 900 * time.Millisecond, agentproto.ReasonModelFileSlow}} {
		t.Run(c.name, func(t *testing.T) {
			s := newSlowOpens()
			s.delay["m.gguf"] = c.delay
			e := slowEnv(t, s)
			e.cfg.StartBudget, e.cfg.ModelOpenLimit = 1200*time.Millisecond, 10*time.Second
			e.cfg.PortRetry = 400 * time.Millisecond
			e.gate.devWait = 300 * time.Millisecond // the check gets 1.2 - 0.4 - 0.3 = 0.5 s
			e.m = e.newManager()
			e.portBusy = 1 // busy when the port wait starts, free at its next look
			t0 := time.Now()
			_, ref := e.m.Start(context.Background(), modelReq("h1"))
			d := time.Since(t0)
			if d > 1200*time.Millisecond {
				t.Fatalf("answered after %v, past the budget", d)
			}
			if c.want == "" {
				if ref != nil {
					t.Fatalf("refused after %v: %+v", d, ref)
				}
				return
			}
			checkRef(t, ref, 503, c.want)
			// the time given: what the device read left of the budget (0.5 s,
			// less when this machine is slow)
			_, rest, ok := strings.Cut(ref.Body.Message, "m.gguf: model file slow to open (no answer after ")
			given, err := time.ParseDuration(strings.TrimSuffix(rest, ")"))
			if !ok || err != nil || given <= 0 || given > 500*time.Millisecond {
				t.Fatalf("message %q: %v", ref.Body.Message, err)
			}
		})
	}
}

// Other errors keep today's answer: model_not_found at once with the error
// text, never model_file_slow (a permission error is not a slow share).
func TestModelFileOtherErrorsStayNotFound(t *testing.T) {
	for _, err := range []error{os.ErrPermission, errors.New("read m.gguf: input/output error"), errors.New("read m.gguf: is a directory")} {
		e := modelEnv(t)
		e.openModel = func(string) (io.ReadCloser, error) { return nil, err }
		e.m = e.newManager()
		t0 := time.Now()
		_, ref := e.m.Start(context.Background(), modelReq("h1"))
		checkRef(t, ref, 404, agentproto.ReasonModelNotFound)
		if time.Since(t0) > time.Second || !strings.Contains(ref.Body.Message, err.Error()) {
			t.Fatalf("%v: %+v", err, ref)
		}
	}
}

// S1: a launch queued behind another launch's slow check (waiting for the
// start lock) still answers inside the budget counted from its arrival:
// a refusal, never late. Scaled: a 0.9 s budget for the 28 s, so the check
// ends by 0.6 s after the request arrived.
func TestQueuedLaunchStillAnswersInsideTheBudget(t *testing.T) {
	s := newSlowOpens()
	s.hang["m.gguf"] = true
	defer close(s.release)
	e := slowEnv(t, s)
	e.cfg.StartBudget, e.cfg.ModelOpenLimit = 900*time.Millisecond, 10*time.Second
	e.cfg.PortRetry = 300 * time.Millisecond
	e.m = e.newManager()
	type answer struct {
		ref *Refusal
		d   time.Duration
	}
	first := make(chan answer, 1)
	go func() {
		t0 := time.Now()
		_, ref := e.m.Start(context.Background(), modelReq("h1"))
		first <- answer{ref, time.Since(t0)}
	}()
	time.Sleep(200 * time.Millisecond) // the second arrives while the first holds the lock
	t0 := time.Now()
	_, ref := e.m.Start(context.Background(), modelReq("h2"))
	d := time.Since(t0)
	a := <-first
	for i, x := range []answer{a, {ref, d}} {
		if x.d > 900*time.Millisecond {
			t.Fatalf("launch %d answered after %v, past its budget", i+1, x.d)
		}
		checkRef(t, x.ref, 503, agentproto.ReasonModelFileSlow)
	}
	if d < 500*time.Millisecond || d > 850*time.Millisecond {
		t.Fatalf("the queued launch took %v: its check ends 0.6 s after it arrived, not after it got the lock", d)
	}
}

// S1: a request that arrives with none of the check's time left (a long
// device read before it) is refused at once, with no open started.
func TestLaunchWithNoBudgetLeftIsRefusedAtOnce(t *testing.T) {
	s := newSlowOpens()
	e := slowEnv(t, s)
	e.cfg.StartBudget = 900 * time.Millisecond
	e.cfg.PortRetry = 300 * time.Millisecond
	e.gate.devWait = 650 * time.Millisecond // past the check's 0.6 s
	e.m = e.newManager()
	t0 := time.Now()
	_, ref := e.m.Start(context.Background(), modelReq("h1"))
	checkRef(t, ref, 503, agentproto.ReasonModelFileSlow)
	if d := time.Since(t0); d > 850*time.Millisecond || !strings.Contains(ref.Body.Message, "model file not checked") {
		t.Fatalf("after %v: %q", d, ref.Body.Message)
	}
	if n := s.count("m.gguf"); n != 0 {
		t.Fatalf("%d opens started", n)
	}
}

// S1: the check ends when the request is cancelled (Potluck gave up or the
// connection dropped): nothing is started after it.
func TestModelCheckEndsWithTheRequest(t *testing.T) {
	s := newSlowOpens()
	s.hang["m.gguf"] = true
	defer close(s.release)
	e := slowEnv(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	t0 := time.Now()
	_, ref := e.m.Start(ctx, modelReq("h1"))
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("answered after %v: the cancel did not end the check", d)
	}
	checkRef(t, ref, 503, agentproto.ReasonModelFileSlow)
	if e.m.CurrentID() != nil || e.nSpecs() != 0 {
		t.Fatal("a launch was started after the request ended")
	}
}

func (e *env) nSpecs() int {
	e.runner.mu.Lock()
	defer e.runner.mu.Unlock()
	return len(e.runner.specs)
}
