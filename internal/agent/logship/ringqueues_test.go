package logship

import (
	"fmt"
	"math/rand"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

func launchKey(i int) Key {
	return Key{Source: agentproto.LogSourceLaunch, LaunchID: "ln-" + strconv.Itoa(i)}
}

// checkRing checks that there is a queue only for a key with lines, that the
// heap has the same queues, each at its place and none older than its parent,
// and that there is at most one dropped count per source beside them.
func checkRing(t *testing.T, r *Ring, sources int) {
	t.Helper()
	if len(r.order) != len(r.queues) || len(r.queues) > r.Len() || len(r.lost) > sources || r.Bytes() > r.Max() {
		t.Fatalf("%d queues, %d in the heap, %d lines, %d counts, %d bytes", len(r.queues), len(r.order), r.Len(), len(r.lost), r.Bytes())
	}
	for i, q := range r.order {
		if q.at != i || r.queues[q.key] != q || q.len() == 0 || i > 0 && r.order.Less(i, (i-1)/2) {
			t.Fatalf("heap place %d: %+v", i, q.key)
		}
	}
}

// Every launch has its own id, and a retried one may log only a line or two.
// While nothing can be sent, the queues of launches whose lines were dropped
// must go, and a line must not cost more the more launches there were.
func TestRingWithALaunchIDPerLine(t *testing.T) {
	const n = 100_000
	r := NewRing(1 << 20)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	began := time.Now()
	for i := range n {
		r.Add(launchKey(i), Line{Msg: "load step"})
	}
	// About 0.1 s; with a look at every queue for every line, minutes.
	if d := time.Since(began); d > 15*time.Second {
		t.Errorf("%d lines took %s", n, d)
	}
	checkRing(t, r, 1)
	held := r.Len()
	if r.DroppedTotal() != uint64(n-held) || held == 0 || held == n {
		t.Fatalf("%d held, %d dropped", held, r.DroppedTotal())
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("%d queues, heap grew %d bytes", len(r.queues), int64(after.HeapAlloc)-int64(before.HeapAlloc))

	// What is left comes out oldest first, and the first batch of the source
	// says how many lines went before it.
	for i := n - held; i < n; i++ {
		k, lines, dropped, ok := r.Take(1<<20, estimate(8192))
		want := uint64(0)
		if i == n-held {
			want = uint64(n - held)
		}
		if !ok || k != launchKey(i) || len(lines) != 1 || dropped != want {
			t.Fatalf("batch %d: %v, %d lines, %d dropped (want %d), %v", i, k, len(lines), dropped, want, ok)
		}
	}
	if _, _, _, ok := r.Take(1<<20, estimate(8192)); ok || !r.Empty() || r.Bytes() != 0 {
		t.Fatal("the ring is not empty")
	}
}

// The lines of a launch of which nothing is left are still counted, for its
// source: with the next batch of the source, or alone.
func TestRingCountsDropsOfKeysWithNoLine(t *testing.T) {
	one := (&Line{Msg: "x"}).size()
	r := NewRing(2 * one)
	for i := range 4 {
		r.Add(launchKey(i), Line{Msg: "x"})
	}
	r.Add(AgentKey, Line{Msg: "x"}) // launches 0 to 2 are gone now
	checkRing(t, r, 1)
	for _, want := range []struct {
		k       Key
		lines   int
		dropped uint64
	}{{launchKey(3), 1, 3}, {AgentKey, 1, 0}} {
		if k, lines, dropped, ok := r.Take(1<<20, estimate(8192)); !ok || k != want.k || len(lines) != want.lines || dropped != want.dropped {
			t.Fatalf("%v, %d lines, %d dropped; want %+v", k, len(lines), dropped, want)
		}
	}
	// Only drops: refused by Potluck after they were taken, or too large.
	r.Dropped(launchKey(3), 2)
	r.Add(launchKey(9), Line{Msg: fmt.Sprintf("%4096d", 1)})
	if r.Empty() {
		t.Fatal("drops to report, and the ring says it is empty")
	}
	if k, lines, dropped, ok := r.Take(1<<20, estimate(8192)); !ok || k != launchKey(9) || len(lines) != 0 || dropped != 3 {
		t.Fatalf("%v, %d lines, %d dropped", k, len(lines), dropped)
	}
	if !r.Empty() || r.DroppedTotal() != 6 {
		t.Fatalf("empty %v, %d dropped", r.Empty(), r.DroppedTotal())
	}
}

// Any mix of adding, dropping and taking: each batch is of the key with the
// oldest line, the lines of a key stay in order, and every line added is
// either taken or reported as dropped, once.
func TestRingKeepsOrderAndCounts(t *testing.T) {
	rnd := rand.New(rand.NewSource(7))
	r := NewRing(40 * lineOverhead)
	keys := []Key{AgentKey, JournalKey}
	for i := range 30 {
		keys = append(keys, launchKey(i))
	}
	added := map[string]int{} // by source
	out := map[string]int{}
	last := map[Key]int{}
	take := func() bool {
		oldest := -1
		for _, q := range r.queues {
			for _, l := range q.lines[q.head:] {
				if n, _ := strconv.Atoi(l.Msg); oldest < 0 || n < oldest {
					oldest = n
				}
			}
		}
		k, lines, dropped, ok := r.Take(300, estimate(8192))
		if !ok {
			return false
		}
		out[k.Source] += len(lines) + int(dropped)
		for i, l := range lines {
			n, _ := strconv.Atoi(l.Msg)
			if i == 0 && n != oldest || n <= last[k] {
				t.Fatalf("%v: line %d after %d, the oldest is %d", k, n, last[k], oldest)
			}
			last[k] = n
		}
		return true
	}
	for i := 1; i <= 50_000; i++ {
		k := keys[rnd.Intn(len(keys))]
		switch rnd.Intn(20) {
		case 0:
			take()
		case 1:
			r.Dropped(k, 2)
			added[k.Source] += 2
		default:
			r.Add(k, Line{Msg: strconv.Itoa(i)})
			added[k.Source]++
		}
		if i%100 == 0 {
			checkRing(t, r, 3)
		}
	}
	for take() {
	}
	checkRing(t, r, 0)
	for src, n := range added {
		if out[src] != n {
			t.Errorf("%s: %d lines added, %d taken or reported", src, n, out[src])
		}
	}
}
