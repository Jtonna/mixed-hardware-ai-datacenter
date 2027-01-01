// Package logship is the agent's log shipper (CR-10, design section 5,
// agent contract 11.3): a ring in RAM, one background sender, and the
// producers that feed the ring (the agent's own lines, launch output, the
// machine's journal).
//
// The one rule above all: shipping never blocks the agent. A producer puts a
// line into the ring and returns; it never waits for room, for the sender or
// for Potluck. The ring's lock is held only for memory work (append, drop,
// take a batch out); nothing holds it during I/O. The sender is one
// goroutine that does all the network work.
package logship

import (
	"container/heap"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultBufferBytes is the ring's size when nothing else is set
// (--log-buffer-mib 8).
const DefaultBufferBytes = 8 << 20

// lineOverhead is what one line costs in the ring beyond its strings: the
// Line struct and its slot in the queue. It is counted so that many short
// lines cannot grow the ring past its bound.
const lineOverhead = 128

// Key names one stream of batches. A request to Potluck carries lines of one
// source, and for launch output of one launch.
type Key struct {
	Source   string // agent, launch or journal
	LaunchID string // only for launch
	// Profile and Instance name the program a line of Potluck's own host
	// output comes from (internal/selflog), InstanceKey its load. The agent
	// leaves them empty.
	Profile     string
	Instance    string
	InstanceKey string
}

// Line is one log line in the ring.
type Line struct {
	// Mono is the agent's clock (CLOCK_BOOTTIME) when the line was produced.
	Mono time.Duration
	// At is Potluck's time for the line, Unix nanoseconds; 0 until a time
	// anchor is known. Never the node's wall clock.
	At         int64
	Msg        string
	Level      string
	Unit       string
	Stream     string
	Truncated  bool
	TimeSource string // "arrival" when the line's own time could not be used
	// InstanceKey and Profile name the load a line of Potluck's own log is
	// about. They are the line's and not the Key's: a queue for each load
	// would grow without bound while the store is away. The agent leaves them
	// empty.
	InstanceKey string
	Profile     string

	seq uint64
}

func (l *Line) size() int {
	return lineOverhead + len(l.Msg) + len(l.Level) + len(l.Unit) + len(l.Stream) + len(l.TimeSource) + len(l.InstanceKey) + len(l.Profile)
}

// queue holds the lines of one key. One that is in the ring has a line: a
// queue that loses its last one goes (Ring.removeLocked).
type queue struct {
	key     Key
	at      int    // its place in Ring.order
	lines   []Line // lines[head:] are kept, oldest first
	head    int
	bytes   int
	dropped uint64 // lines of this key dropped since its last batch
}

func (q *queue) len() int { return len(q.lines) - q.head }

func (q *queue) popFront() Line {
	l := q.lines[q.head]
	q.lines[q.head] = Line{} // let the strings go
	q.head++
	q.bytes -= l.size()
	if q.head > 64 && q.head*2 > len(q.lines) {
		n := copy(q.lines, q.lines[q.head:])
		for i := n; i < len(q.lines); i++ {
			q.lines[i] = Line{}
		}
		q.lines, q.head = q.lines[:n], 0
	}
	return l
}

// byAge is a heap (container/heap) of the queues: the one with the oldest
// line is first.
type byAge []*queue

func (h byAge) Len() int           { return len(h) }
func (h byAge) Less(i, j int) bool { return h[i].lines[h[i].head].seq < h[j].lines[h[j].head].seq }
func (h byAge) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].at, h[j].at = i, j }
func (h *byAge) Push(x any)        { q := x.(*queue); q.at = len(*h); *h = append(*h, q) }
func (h *byAge) Pop() any {
	old := *h
	q := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return q
}

// loss is what was dropped of one source and is in no queue: the lines of
// keys that have no line left. key is the last of those keys.
type loss struct {
	key     Key
	dropped uint64
}

// Ring holds lines in RAM, at most max bytes (counted with lineOverhead per
// line). When a line does not fit, the oldest lines of all keys go first.
// The ring never touches a disk.
//
// There is a queue only for a key with a line in the ring: launch ids are
// new for every launch, so while nothing can be sent queues kept for their
// dropped counts would grow without bound. Those counts are kept per source.
type Ring struct {
	max int

	mu     sync.Mutex
	bytes  int
	seq    uint64
	queues map[Key]*queue
	order  byAge           // the same queues
	lost   map[string]loss // by source

	dropped atomic.Uint64 // every line lost, since the start
}

// NewRing returns a ring of max bytes (DefaultBufferBytes when max <= 0).
func NewRing(max int) *Ring {
	if max <= 0 {
		max = DefaultBufferBytes
	}
	return &Ring{max: max, queues: map[Key]*queue{}, lost: map[string]loss{}}
}

// Max is the ring's bound in bytes.
func (r *Ring) Max() int { return r.max }

// Add puts a line into the ring. It never waits for room: older lines are
// dropped to make it. A line larger than the whole ring is dropped.
func (r *Ring) Add(k Key, l Line) {
	n := l.size()
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > r.max {
		r.droppedLocked(k, 1)
		r.dropped.Add(1)
		return
	}
	for r.bytes+n > r.max && r.dropOldestLocked() {
	}
	r.seq++
	l.seq = r.seq
	q := r.queues[k]
	if q == nil {
		q = &queue{key: k, lines: []Line{l}}
		r.queues[k] = q
		heap.Push(&r.order, q)
	} else {
		q.lines = append(q.lines, l)
	}
	q.bytes += n
	r.bytes += n
}

// droppedLocked counts n dropped lines of key k: in its queue, or for its
// source when it has none.
func (r *Ring) droppedLocked(k Key, n uint64) {
	if q := r.queues[k]; q != nil {
		q.dropped += n
		return
	}
	r.lost[k.Source] = loss{key: k, dropped: r.lost[k.Source].dropped + n}
}

// removeLocked takes q, which has no line left, out of the ring. Its dropped
// count stays, for its source.
func (r *Ring) removeLocked(q *queue) {
	heap.Remove(&r.order, q.at)
	delete(r.queues, q.key)
	if q.dropped > 0 {
		r.droppedLocked(q.key, q.dropped)
	}
}

// dropOldestLocked drops the oldest line of all keys and counts it against
// its key.
func (r *Ring) dropOldestLocked() bool {
	if len(r.order) == 0 {
		return false
	}
	q := r.order[0]
	l := q.popFront()
	r.bytes -= l.size()
	q.dropped++
	r.dropped.Add(1)
	r.poppedLocked(q)
	return true
}

// poppedLocked puts q in its place after lines were taken from its front.
func (r *Ring) poppedLocked(q *queue) {
	if q.len() == 0 {
		r.removeLocked(q)
		return
	}
	heap.Fix(&r.order, q.at)
}

// Dropped counts n lines of key k that were lost before they reached the
// ring (over the byte rate, too long to read, refused by Potluck). The next
// batch of k says so, or when k has no line in the ring, the next of its
// source.
func (r *Ring) Dropped(k Key, n uint64) {
	if n == 0 {
		return
	}
	func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.droppedLocked(k, n)
	}()
	r.dropped.Add(n)
}

// DroppedTotal is every line lost since the start.
func (r *Ring) DroppedTotal() uint64 { return r.dropped.Load() }

// Bytes is what the ring holds now, in the bytes it counts.
func (r *Ring) Bytes() int { r.mu.Lock(); defer r.mu.Unlock(); return r.bytes }

// Len is the number of lines held.
func (r *Ring) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, q := range r.queues {
		n += q.len()
	}
	return n
}

// Empty reports whether there is nothing to send: no line and no drop to
// report.
func (r *Ring) Empty() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queues) == 0 && len(r.lost) == 0
}

// Clear drops everything without counting it (shipping was switched off).
func (r *Ring) Clear() {
	func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.queues, r.order, r.lost = map[Key]*queue{}, nil, map[string]loss{}
		r.bytes = 0
	}()
}

// Take takes the next batch out of the ring: lines of one key, the key whose
// oldest line is the oldest of all, while their estimated encoded size stays
// within budget. dropped is how many lines of that key were lost since its
// last batch, with those of its source that are in no queue; the caller puts
// a line saying so first. With no line left, a source with only drops to
// report gives a batch of its last key and no lines. ok is false when there
// is nothing to send.
func (r *Ring) Take(budget int, estimate func(*Line) int) (k Key, lines []Line, dropped uint64, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.order) == 0 {
		for src, l := range r.lost {
			delete(r.lost, src)
			return l.key, nil, l.dropped, true
		}
		return Key{}, nil, 0, false
	}
	q := r.order[0]
	k = q.key
	dropped, q.dropped = q.dropped+r.lost[k.Source].dropped, 0
	delete(r.lost, k.Source)
	used := 0
	for q.len() > 0 {
		e := estimate(&q.lines[q.head])
		if len(lines) > 0 && used+e > budget {
			break
		}
		used += e
		l := q.popFront()
		r.bytes -= l.size()
		lines = append(lines, l)
	}
	r.poppedLocked(q)
	return k, lines, dropped, true
}
