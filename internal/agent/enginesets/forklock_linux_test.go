package enginesets

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/forkcheck"
)

// Other starts go on while a set is fetched, and the set's program is not
// open for writing during the wait for the network.
func TestForksDuringAFetch(t *testing.T) {
	prog := forkcheck.Program("ok")
	st := newStore()
	st.add("eng", "b1", map[string]string{"prog": string(prog)}, nil)
	var root string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/prog") {
			forkcheck.ServeWithForks(t, w, prog, root)
			return
		}
		st.ServeHTTP(w, r)
	}))
	defer srv.Close()
	var s *Store
	s, root = newTestStore(t, srv, nil)
	set, _, err := s.Acquire(context.Background(), "eng", "b1", 0)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := set.Program("prog")
	if out, err := exec.Command(p).Output(); err != nil || string(out) != "ok\n" {
		t.Fatalf("%q, %v", out, err)
	}
}

// A program just fetched starts while other programs are started all the
// time: none of their children holds it open ("text file busy").
func TestFetchedProgramStartsWhileOthersFork(t *testing.T) {
	const n = 150
	st := newStore()
	prog := string(forkcheck.Program("ok"))
	for i := range n {
		st.add("eng", fmt.Sprintf("b%d", i), map[string]string{"prog": prog}, nil)
	}
	srv := httptest.NewServer(st)
	defer srv.Close()
	s, _ := newTestStore(t, srv, func(c *Config) { c.EvictIdle = true })
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				exec.Command("/bin/true").Run()
			}
		})
	}
	defer wg.Wait()
	defer stop.Store(true)
	for i := range n {
		b := fmt.Sprintf("b%d", i)
		set, _, err := s.Acquire(context.Background(), "eng", b, 0)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := set.Program("prog")
		if err := exec.Command(p).Run(); err != nil {
			t.Errorf("start %d: %v", i, err)
		}
		s.Release("eng", b)
	}
}
