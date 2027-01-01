package launch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// S2: two checks of the same file inside the limit share one open.
func TestModelChecksInsideTheLimitShareOneOpen(t *testing.T) {
	s := newSlowOpens()
	s.delay["m.gguf"] = 200 * time.Millisecond
	e := slowEnv(t, s)
	e.cfg.ModelOpenLimit = time.Second
	e.m = e.newManager()
	p := filepath.Join(e.cfg.ModelDir, "m.gguf")
	var wg sync.WaitGroup
	refs := make([]*Refusal, 2)
	for i := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			refs[i] = e.m.checkModelFiles(context.Background(), time.Now(), []string{"m.gguf"}, []string{p})
		}()
		time.Sleep(50 * time.Millisecond)
	}
	wg.Wait()
	if refs[0] != nil || refs[1] != nil {
		t.Fatalf("%+v %+v", refs[0], refs[1])
	}
	if n := s.count("m.gguf"); n != 1 {
		t.Fatalf("%d opens, want one shared", n)
	}
}

// S2: a check that starts after the open in flight is older than the limit
// does not get that open's late result: it opens afresh and is answered by
// its own open (accepted while the old one still hangs).
func TestOldOpenIsNotJoined(t *testing.T) {
	first := make(chan struct{})
	var mu sync.Mutex
	n := 0
	open := func(p string) (io.ReadCloser, error) {
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		if k == 1 {
			<-first // the first open hangs until the end
		}
		return os.Open(p)
	}
	defer close(first)
	e := modelEnv(t)
	e.openModel = open
	e.cfg.ModelOpenLimit = 200 * time.Millisecond
	e.m = e.newManager()
	_, ref := e.m.Start(context.Background(), modelReq("h1"))
	checkRef(t, ref, 503, "model_file_slow")
	t0 := time.Now()
	if _, ref := e.m.Start(context.Background(), modelReq("h2")); ref != nil {
		t.Fatalf("the second launch got the old open's state: %+v", ref)
	}
	if d := time.Since(t0); d > 150*time.Millisecond {
		t.Fatalf("answered after %v", d)
	}
	mu.Lock()
	defer mu.Unlock()
	if n != 2 {
		t.Fatalf("%d opens", n)
	}
}

// A finished open is let go at once: the next check, inside the limit,
// opens the file again and is answered by that open (a finished open is
// never joined, and its result is never reused).
func TestFinishedOpenIsNotReused(t *testing.T) {
	s := newSlowOpens()
	e := slowEnv(t, s)
	e.cfg.ModelOpenLimit = time.Second
	e.m = e.newManager()
	p := filepath.Join(e.cfg.ModelDir, "m.gguf")
	for i := range 2 {
		t0 := time.Now()
		if ref := e.m.checkModelFiles(context.Background(), time.Now(), []string{"m.gguf"}, []string{p}); ref != nil {
			t.Fatalf("check %d: %+v", i+1, ref)
		}
		if d := time.Since(t0); d > 300*time.Millisecond {
			t.Fatalf("check %d answered after %v", i+1, d)
		}
		time.Sleep(20 * time.Millisecond) // the finished open has let go
	}
	if n := s.count("m.gguf"); n != 2 {
		t.Fatalf("%d opens, want one per check", n)
	}
}

// S5: with maxAbandonedOpens opens stuck for good, a share that answers
// again lets launches go on: the next open answers and its launch is
// accepted, and so is every one after it. The bound still holds: when a
// later open hangs too and grows old, a launch is refused at once and opens
// nothing.
func TestStuckOldOpensDoNotRefuseOnceTheShareAnswers(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	var mu sync.Mutex
	n := 0
	hangs := map[int]bool{1: true, 2: true, maxAbandonedOpens + 3: true}
	e := modelEnv(t)
	e.openModel = func(p string) (io.ReadCloser, error) {
		mu.Lock()
		n++
		h := hangs[n]
		mu.Unlock()
		if h {
			<-stuck
		}
		return os.Open(p)
	}
	e.cfg.ModelOpenLimit = 300 * time.Millisecond
	e.m = e.newManager()
	p := filepath.Join(e.cfg.ModelDir, "m.gguf")
	check := func() *Refusal {
		return e.m.checkModelFiles(context.Background(), time.Now(), []string{"m.gguf"}, []string{p})
	}
	opens := func() int { mu.Lock(); defer mu.Unlock(); return n }
	for range maxAbandonedOpens {
		checkRef(t, check(), 503, "model_file_slow")
	}
	for i := range 2 { // the share is back; the old opens stay stuck
		if ref := check(); ref != nil {
			t.Fatalf("check %d after the share answered: %+v", i+1, ref)
		}
	}
	checkRef(t, check(), 503, "model_file_slow") // the share hangs again
	was := opens()
	if was != maxAbandonedOpens+3 {
		t.Fatalf("%d opens, want %d", was, maxAbandonedOpens+3)
	}
	t0 := time.Now()
	ref := check()
	checkRef(t, ref, 503, "model_file_slow")
	if d := time.Since(t0); d > 150*time.Millisecond || opens() != was || !strings.Contains(ref.Body.Message, "3 earlier opens of it have not answered") {
		t.Fatalf("after %v, %d opens: %q", d, opens(), ref.Body.Message)
	}
}
