package launch

import (
	"context"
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
// answered when the time is spent refuses it model_file_slow.
//
// The time also fits the launch's budget: the check ends no later than
// StartBudget after the request arrived (before the device-read wait and
// the start lock), less the time the worker probes and the port retry may
// take after it, and it ends when the request is cancelled. A request
// that arrives with none of that time left is refused at once.
//
// An open cannot be cancelled. It stays in m.opens until it answers, and a
// later check of the same path waits on it instead of starting another, so
// a stuck share holds one goroutine per file, not one per launch. Nothing
// waits for these at shutdown.

// modelOpen is an open and one-byte read in flight.
type modelOpen struct {
	started time.Time
	subs    map[chan modelOpenResult]int // the waiting checks and their file index
}

type modelOpenResult struct {
	i   int
	err error
}

// checkModelFiles checks the files (names as the request gave them, for the
// messages; paths to open); nil when every file was read. entered is when
// the request arrived (Start's entry).
func (m *Manager) checkModelFiles(ctx context.Context, entered time.Time, names, paths []string) *Refusal {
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
	now := time.Now()
	limit := m.modelCheckLimit(entered, now)
	if limit <= 0 {
		return refuse(agentproto.ReasonModelFileSlow, "%s: model file not checked: the request waited %s before the check, which leaves no time of the launch's %s",
			strings.Join(names, ", "), now.Sub(entered).Round(100*time.Millisecond), m.cfg.StartBudget)
	}
	ch := make(chan modelOpenResult, len(paths)) // never blocks a finishing open
	joined := make([]*modelOpen, 0, len(paths))
	defer func() { m.leaveOpens(joined, ch) }()
	for i, p := range paths {
		o, _ := m.joinOpen(p, ch, i, now)
		joined = append(joined, o)
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	done := make([]bool, len(paths))
	slow := func() string {
		var s []string
		for i, d := range done {
			if !d {
				s = append(s, names[i])
			}
		}
		return strings.Join(s, ", ")
	}
	for left := len(paths); left > 0; left-- {
		select {
		case r := <-ch:
			if r.err != nil {
				return refuse(agentproto.ReasonModelNotFound, "%s: %v", names[r.i], r.err)
			}
			done[r.i] = true
		case <-timer.C:
			return refuse(agentproto.ReasonModelFileSlow, "%s: model file slow to open (no answer after %s)", slow(), limit.Round(100*time.Millisecond))
		case <-ctx.Done():
			// Nobody reads this answer; it keeps the launch from going on.
			return refuse(agentproto.ReasonModelFileSlow, "%s: the request ended before the model file answered", slow())
		}
	}
	return nil
}

// modelCheckLimit is the check's time: ModelOpenLimit, but no later than
// StartBudget after entered less the time the worker probes and the port
// retry may take after it (with the defaults: 20 s after entered). Zero or
// less: no time is left.
func (m *Manager) modelCheckLimit(entered, now time.Time) time.Duration {
	left := entered.Add(m.cfg.StartBudget - m.cfg.WorkerProbeTimeout - m.cfg.PortRetry).Sub(now)
	return min(m.cfg.ModelOpenLimit, left)
}

// joinOpen makes ch hear the result of path's open as index i, starting
// the open unless one is already in flight.
func (m *Manager) joinOpen(path string, ch chan modelOpenResult, i int, now time.Time) (*modelOpen, int) {
	m.opensMu.Lock()
	defer m.opensMu.Unlock()
	if m.opens == nil {
		m.opens = map[string]*modelOpen{}
	}
	if o := m.opens[path]; o != nil {
		o.subs[ch] = i
		return o, 0
	}
	o := &modelOpen{started: now, subs: map[chan modelOpenResult]int{ch: i}}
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
	return o, 0
}

// leaveOpens stops ch from hearing the opens it joined.
func (m *Manager) leaveOpens(joined []*modelOpen, ch chan modelOpenResult) {
	m.opensMu.Lock()
	defer m.opensMu.Unlock()
	for _, o := range joined {
		delete(o.subs, ch)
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
