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
// total, not a limit per file. The check also ends early enough that the
// steps after it (worker probes, port retry) fit in StartBudget, counted
// from Start's entry: a device read Start waited for shortens the check. A file that answers with an error (missing,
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
// messages; paths to open); nil when every file was read. entered is when
// Start began.
func (m *Manager) checkModelFiles(entered time.Time, names, paths []string) *Refusal {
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
	limit := m.modelCheckLimit(entered, time.Now())
	timer := time.NewTimer(limit)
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
			return refuse(agentproto.ReasonModelFileSlow, "%s: model file slow to open (no answer after %s)",
				strings.Join(slow, ", "), limit.Round(100*time.Millisecond))
		}
	}
	return nil
}

// minModelCheck is the least time a check gets when a long device read
// already spent Start's budget: a file is never called slow on no wait.
const minModelCheck = time.Second

// modelCheckLimit is the check's time: ModelOpenLimit, but no later than
// StartBudget after entered less the time the worker probes and the port
// retry may take after it (with the defaults: 20 s after entered).
func (m *Manager) modelCheckLimit(entered, now time.Time) time.Duration {
	limit := m.cfg.ModelOpenLimit
	if left := entered.Add(m.cfg.StartBudget - m.cfg.WorkerProbeTimeout - m.cfg.PortRetry).Sub(now); left < limit {
		limit = left
	}
	return max(limit, minModelCheck)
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
