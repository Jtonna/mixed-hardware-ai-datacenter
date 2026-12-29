package launch

import (
	"context"
	"io"
	"os"
	"path/filepath"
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
	e := hostEnv(t)
	e.openModel = open
	e.cfg.ModelOpenLimit = 200 * time.Millisecond
	e.m = e.newManager()
	_, ref := e.m.Start(context.Background(), hostReq("h1"))
	checkRef(t, ref, 503, "model_file_slow")
	t0 := time.Now()
	if _, ref := e.m.Start(context.Background(), hostReq("h2")); ref != nil {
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
