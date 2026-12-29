package measure

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
)

var ckptPats = []*regexp.Regexp{regexp.MustCompile("context checkpoint"), regexp.MustCompile("buffer size")}

// After Take, a NewFilterAfter filter keeps the NEWEST MaxLines matches,
// oldest first, and counts the ones that gave way; TakeAfter stops it.
func TestFilterAfterKeepsTheNewest(t *testing.T) {
	f := NewFilterAfter(ckptPats)
	f.Feed("x CUDA0 model buffer size = 1 MiB")
	f.Feed("noise")
	if l, _ := f.Take(); len(l) != 1 {
		t.Fatalf("load lines %v", l)
	}
	n := MaxLines + 10
	for i := 0; i < n; i++ {
		f.Feed(fmt.Sprintf("created context checkpoint %d", i))
		f.Feed("not this one")
	}
	got, gaveWay := f.TakeAfter()
	if len(got) != MaxLines || gaveWay != 10 || got[0] != "created context checkpoint 10" || got[len(got)-1] != fmt.Sprintf("created context checkpoint %d", n-1) {
		t.Fatalf("%d lines, %d gave way, first %q last %q", len(got), gaveWay, got[0], got[len(got)-1])
	}
	f.Feed("created context checkpoint late")
	if l, d := f.TakeAfter(); len(l) != 0 || d != 0 {
		t.Fatalf("after TakeAfter: %v %d", l, d)
	}
	// cut lines stay cut
	g := NewFilterAfter(ckptPats)
	g.Take()
	g.Feed("context checkpoint " + strings.Repeat("y", 3*MaxLineBytes))
	if l, _ := g.TakeAfter(); len(l) != 1 || len(l[0]) != MaxLineBytes {
		t.Fatalf("cut: %d", len(l[0]))
	}
}

// A filter made with NewFilter keeps nothing after Take and has no second
// part.
func TestFilterStopsAtTake(t *testing.T) {
	f := NewFilter(ckptPats)
	f.Take()
	f.Feed("created context checkpoint 1")
	if l, d := f.TakeAfter(); l != nil || d != 0 {
		t.Fatalf("%v %d", l, d)
	}
	if len(f.ring) != 0 {
		t.Fatal("kept after Take")
	}
}

// Feeding while taking is safe (run with -race).
func TestFilterAfterConcurrent(t *testing.T) {
	f := NewFilterAfter(ckptPats)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20000; i++ {
			f.Feed("created context checkpoint")
		}
	}()
	f.Take()
	wg.Wait()
	l, d := f.TakeAfter()
	if len(l) > MaxLines || len(l)+d > 20000 {
		t.Fatalf("%d %d", len(l), d)
	}
}

// The cost per line on the log path. "stopped" is what a filter costs
// once it keeps nothing more; a profile without log_match has no filter at
// all, and kind llama's log handling does not go through one.
func BenchmarkFilterFeed(b *testing.B) {
	match := "1.00.000.000 I slot update_slots: id  0 | task 3 | created context checkpoint 2 of 32 (pos_min = 1399, pos_max = 1399, n_tokens = 1400, size = 50.251 MiB)"
	miss := "1.00.000.000 I slot update_slots: id  0 | task 3 | prompt processing progress, n_past = 1400, n_tokens = 512, progress = 0.75"
	pats := []*regexp.Regexp{}
	for _, p := range []string{"buffer size", "constructing llama_context", `reserving \.\.\.`, "reserve took", "context checkpoint", "llama_memory_recurrent: size"} {
		pats = append(pats, regexp.MustCompile(p))
	}
	for _, c := range []struct {
		name  string
		after bool
		take  bool
		line  string
		stop  bool
	}{
		{"before-ready/miss", true, false, miss, false},
		{"before-ready/match", true, false, match, false},
		{"after-ready/miss", true, true, miss, false},
		{"after-ready/match-ring", true, true, match, false},
		{"stopped", false, true, match, false},
	} {
		b.Run(c.name, func(b *testing.B) {
			f := NewFilter(pats)
			if c.after {
				f = NewFilterAfter(pats)
			}
			if c.take {
				f.Take()
			}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				f.Feed(c.line)
			}
		})
	}
}
