package measure

import (
	"regexp"
	"sync"
)

// Bounds of a log filter.
const (
	// MaxLines is the most lines a filter keeps; later matches are counted
	// as dropped.
	MaxLines = 4096
	// MaxLineBytes: a line is cut to this many bytes before it is matched.
	MaxLineBytes = 1024
)

// Filter keeps the log lines of one process that match any of its
// patterns, until Take. Safe for concurrent use: the launch's log copier
// feeds it while the scheduler takes the lines.
type Filter struct {
	pats []*regexp.Regexp

	mu      sync.Mutex
	lines   []string
	dropped int
	taken   bool
}

// NewFilter returns a filter for pats (RE2, compiled by the caller).
func NewFilter(pats []*regexp.Regexp) *Filter {
	return &Filter{pats: pats}
}

// Feed examines one complete line.
func (f *Filter) Feed(line string) {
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
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.taken:
	case len(f.lines) >= MaxLines:
		f.dropped++
	default:
		f.lines = append(f.lines, line)
	}
}

// Take returns the kept lines and the number dropped, and stops the filter:
// lines fed after it are ignored, so a process that runs for days holds no
// log in memory.
func (f *Filter) Take() ([]string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taken = true
	out, n := f.lines, f.dropped
	f.lines = nil
	return out, n
}
