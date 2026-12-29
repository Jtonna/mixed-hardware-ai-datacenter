package launch

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// The model file check before a launch (6.2 step 5, #74): each file the
// launch names is opened and one byte is read. All files are opened at
// once and waited for together, so ModelOpenLimit (20 s) is the launch's
// total, not a limit per file. A file that answers with an error (missing,
// unreadable) refuses the launch model_not_found at once; one that has not
// answered when the limit is spent refuses it model_file_slow.
//
// An open that does not answer (a dead share) cannot be cancelled. It stays
// in m.opens until it answers, and a later check of the same path waits on
// it instead of starting another, so a stuck share holds one goroutine per
// file, not one per launch. Nothing waits for these at shutdown.

// modelOpen is an open and one-byte read in flight.
type modelOpen struct {
	subs map[chan modelOpenResult]int // the waiting checks and their file index
}

type modelOpenResult struct {
	i   int
	err error
}

// checkModelFiles checks the files (names as the request gave them, for the
// messages; paths to open); nil when every file was read.
func (m *Manager) checkModelFiles(names, paths []string) *Refusal {
	// one open per path: a file named twice ({file:x} and files) is one
	seen := map[string]bool{}
	var un, up []string
	for i, p := range paths {
		if !seen[p] {
			seen[p] = true
			un, up = append(un, names[i]), append(up, p)
		}
	}
	names, paths = un, up
	if len(paths) == 0 {
		return nil
	}
	ch := make(chan modelOpenResult, len(paths)) // never blocks a finishing open
	for i, p := range paths {
		m.joinOpen(p, ch, i)
	}
	defer m.leaveOpens(paths, ch)
	timer := time.NewTimer(m.cfg.ModelOpenLimit)
	defer timer.Stop()
	done := make([]bool, len(paths))
	for left := len(paths); left > 0; left-- {
		select {
		case r := <-ch:
			if r.err != nil {
				return refuse(agentproto.ReasonModelNotFound, "%s: %v", names[r.i], r.err)
			}
			done[r.i] = true
		case <-timer.C:
			var slow []string
			for i, d := range done {
				if !d {
					slow = append(slow, names[i])
				}
			}
			return refuse(agentproto.ReasonModelFileSlow, "%s: model file slow to open (no answer to an open and a one-byte read within %s)",
				strings.Join(slow, ", "), m.cfg.ModelOpenLimit)
		}
	}
	return nil
}

// joinOpen makes ch hear the result of path's open as index i, starting
// the open unless one is already in flight.
func (m *Manager) joinOpen(path string, ch chan modelOpenResult, i int) {
	m.opensMu.Lock()
	defer m.opensMu.Unlock()
	if m.opens == nil {
		m.opens = map[string]*modelOpen{}
	}
	if o := m.opens[path]; o != nil {
		o.subs[ch] = i
		return
	}
	o := &modelOpen{subs: map[chan modelOpenResult]int{ch: i}}
	m.opens[path] = o
	go func() {
		err := m.readOneByte(path)
		m.opensMu.Lock()
		defer m.opensMu.Unlock()
		delete(m.opens, path) // the next check opens again (the file may have changed)
		for c, i := range o.subs {
			c <- modelOpenResult{i: i, err: err}
		}
	}()
}

// leaveOpens stops ch from hearing the opens it still waits for.
func (m *Manager) leaveOpens(paths []string, ch chan modelOpenResult) {
	m.opensMu.Lock()
	defer m.opensMu.Unlock()
	for _, p := range paths {
		if o := m.opens[p]; o != nil {
			delete(o.subs, ch)
		}
	}
}

func (m *Manager) readOneByte(path string) error {
	open := m.deps.OpenModel
	if open == nil {
		open = func(p string) (io.ReadCloser, error) { return os.Open(p) }
	}
	f, err := open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var b [1]byte
	if _, err := f.Read(b[:]); err != nil && err != io.EOF {
		return err
	}
	return nil
}
