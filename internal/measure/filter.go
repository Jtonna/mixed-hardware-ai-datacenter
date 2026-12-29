package measure

import (
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

// Bounds of a log filter.
const (
	// MaxLines is the most lines a filter keeps in each of its two parts
	// (until Take, and after it); in the first part later matches are
	// counted as dropped, in the second the oldest give way.
	MaxLines = 4096
	// MaxLineBytes: a line is cut to this many bytes before it is matched.
	MaxLineBytes = 1024
)

// Filter keeps the log lines of one process that match any of its
// patterns. The first part holds the first MaxLines matches until Take (the
// lines of the load, read at ready). A filter made with NewFilterAfter
// then keeps a second part, the newest MaxLines matches since Take, until
// TakeAfter (the lines of the instance's life, read when it ends); any
// other filter stops at Take. A stopped filter costs one atomic load per
// line. Safe for concurrent use: the launch's log copier feeds it while
// the scheduler takes the lines.
type Filter struct {
	pats    []*regexp.Regexp
	after   bool        // keep a second part after Take
	stopped atomic.Bool // nothing more is kept

	mu      sync.Mutex
	lines   []string
	dropped int
	taken   bool
	// ring is the second part: the newest matches since Take, ring[next]
	// the oldest once full; overwritten counts the matches that gave way.
	ring        []string
	next        int
	overwritten int
	// kept counts the matches the second part took, for Kept.
	kept uint64
}

// NewFilter returns a filter for pats (RE2, compiled by the caller) that
// stops at Take.
func NewFilter(pats []*regexp.Regexp) *Filter {
	return &Filter{pats: pats}
}

// NewFilterAfter returns a filter for pats that also keeps the newest
// matches after Take, until TakeAfter.
func NewFilterAfter(pats []*regexp.Regexp) *Filter {
	return &Filter{pats: pats, after: true}
}

// Feed examines one complete line.
func (f *Filter) Feed(line string) {
	if f.stopped.Load() {
		return
	}
	if len(line) > MaxLineBytes {
		line = line[:MaxLineBytes]
	}
	match := false
	for _, p := range f.pats {
		if p.MatchString(line) {
			match = true
			break
		}
	}
	if !match {
		return
	}
	line = strings.Clone(line) // a cut line must not hold its whole original
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.stopped.Load():
	case f.taken:
		f.kept++
		if len(f.ring) < MaxLines {
			f.ring = append(f.ring, line)
			return
		}
		f.ring[f.next] = line
		f.next = (f.next + 1) % MaxLines
		f.overwritten++
	case len(f.lines) >= MaxLines:
		f.dropped++
	default:
		f.lines = append(f.lines, line)
	}
}

// Take returns the first part's lines and the number dropped. A filter
// made with NewFilter stops: lines fed after it are ignored, so a process
// that runs for days holds no log in memory.
func (f *Filter) Take() ([]string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taken = true
	if !f.after {
		f.stopped.Store(true)
	}
	out, n := f.lines, f.dropped
	f.lines = nil
	return out, n
}

// Kept is how many matches the second part has taken so far: a new figure
// says lines came since the last PeekAfter.
func (f *Filter) Kept() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.kept
}

// PeekAfter is TakeAfter without taking: the second part's lines so far,
// oldest first, how many older matches gave way, and Kept then. The filter
// goes on.
func (f *Filter) PeekAfter() ([]string, int, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.taken || !f.after || f.stopped.Load() {
		return nil, 0, f.kept
	}
	out := make([]string, 0, len(f.ring))
	out = append(out, f.ring[f.next:]...)
	out = append(out, f.ring[:f.next]...)
	return out, f.overwritten, f.kept
}

// TakeAfter returns the second part's lines, oldest first, and how many
// older matches gave way, and stops the filter. Before Take, or for a
// filter made with NewFilter, it returns nothing.
func (f *Filter) TakeAfter() ([]string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped.Store(true)
	if !f.taken || !f.after {
		return nil, 0
	}
	out := make([]string, 0, len(f.ring))
	out = append(out, f.ring[f.next:]...)
	out = append(out, f.ring[:f.next]...)
	n := f.overwritten
	f.ring, f.next, f.overwritten = nil, 0, 0
	return out, n
}
