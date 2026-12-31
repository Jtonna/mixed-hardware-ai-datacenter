package scheduler

import (
	"fmt"
	"time"
)

// The structured load report (design 7.6a): a `load` object on a loading
// instance, and `recent_loads` with the outcomes of finished load attempts.
// A load attempt (a "session") begins when its child starts and ends when the
// instance is ready, the load fails, or it is cancelled.

// RecentLoadRetention is how long a finished load attempt stays in
// recent_loads.
const RecentLoadRetention = 120 * time.Second

// Load attempt outcomes.
const (
	LoadReady     = "ready"
	LoadFailed    = "failed"
	LoadCancelled = "cancelled"
)

// LoadReport is the `load` object of a loading instance.
type LoadReport struct {
	SessionID string
	StartedAt int64 // unix ms; the child started
	ElapsedS  float64
	Workers   []string // always empty, as LoadOutcome's
}

// LoadOutcome is one finished load attempt (an entry of recent_loads).
type LoadOutcome struct {
	SessionID  string
	Model      string
	Workers    []string // always empty for the kinds this version runs; /running keeps the field
	Outcome    string   // ready, failed, cancelled
	Reason     string   // plain words; empty for ready
	FinishedAt int64    // unix ms
	LoadS      float64
}

// LoadStart is the payload of the loadStarted feed event.
type LoadStart struct {
	SessionID string
	Model     string
	StartedAt int64 // unix ms
}

// sessionID is unique across restarts: the child's start time in unix ms
// plus the instance id (which restarts from 1 with the scheduler).
func sessionID(at time.Time, iid uint64) string {
	return fmt.Sprintf("ld-%d-%d", at.UnixMilli(), iid)
}

func (in *inst) loadActive() bool {
	return in.sessionID != "" && !in.sessionDone
}

// beginLoad opens the load attempt of an instance whose child just started.
func (c *schedCore) beginLoad(in *inst) {
	in.sessionAt = c.now
	in.sessionID = sessionID(c.now, in.iid)
	in.sessionDone = false
	c.emit(FeedLoadStarted, in.prof.Name, func(e *FeedEvent) {
		e.LoadStarted = &LoadStart{SessionID: in.sessionID, Model: in.prof.Name, StartedAt: c.now.UnixMilli()}
	})
	c.historyLoadStarted(in)
}

// finishLoad closes the load attempt once and records its outcome.
func (c *schedCore) finishLoad(in *inst, outcome, reason string) {
	if !in.loadActive() {
		return
	}
	in.sessionDone = true
	o := LoadOutcome{SessionID: in.sessionID, Model: in.prof.Name, Workers: []string{},
		Outcome: outcome, Reason: reason, FinishedAt: c.now.UnixMilli(), LoadS: round(c.now.Sub(in.sessionAt).Seconds(), 1)}
	c.recent = append([]LoadOutcome{o}, c.recent...)
	c.pruneRecent()
	c.changed = true
	c.emit(FeedLoadFinished, in.prof.Name, func(e *FeedEvent) { cp := o; e.Outcome = &cp })
	c.historyLoadFinished(in, o)
}

// cancelReason puts a stop reason into plain words.
func cancelReason(stop string) string {
	switch stop {
	case "admin":
		return "unloaded while loading"
	case "shutdown":
		return "scheduler shutting down"
	case "":
		return "stopped while loading"
	}
	return stop
}

// pruneRecent drops outcomes older than RecentLoadRetention.
func (c *schedCore) pruneRecent() {
	cut := c.now.Add(-RecentLoadRetention).UnixMilli()
	n := len(c.recent)
	for n > 0 && c.recent[n-1].FinishedAt < cut {
		n--
	}
	c.recent = c.recent[:n]
}

// recentLoads is a copy of the outcomes still retained, newest first.
func (c *schedCore) recentLoads() []LoadOutcome {
	c.pruneRecent()
	return append([]LoadOutcome{}, c.recent...)
}

// loadReport is the `load` object of a loading instance, or nil when it has
// no running load attempt.
func (c *schedCore) loadReport(in *inst) *LoadReport {
	if in.state != stStarting || in.phase != phLoading || !in.loadActive() {
		return nil
	}
	return &LoadReport{SessionID: in.sessionID, StartedAt: in.sessionAt.UnixMilli(), ElapsedS: round(c.now.Sub(in.sessionAt).Seconds(), 1), Workers: []string{}}
}
