package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// What twin test leaves behind: nothing. From the moment its load request is
// sent, every way out of the test goes through leaveNothing, also after an
// interrupt.

var (
	// pollEvery is the time between two status reads.
	pollEvery = 2 * time.Second
	// cleanupWait is how long leaveNothing tries before it says what to
	// unload by hand.
	cleanupWait = 5 * time.Minute
	// callWait bounds one status, load or unload call.
	callWait = 30 * time.Second
)

// statusFails is how many status reads in a row may fail while a load is
// waited for.
const statusFails = 5

// unseenReads is how many status reads in a row must show neither an
// instance nor a queue entry when none was ever seen: a load whose answer
// was lost may still be on its way in.
const unseenReads = 3

// leaveNothing makes sure that the load of profile this tool sent is gone:
// it withdraws it while queued, unloads the instance, and reads the status
// until neither is there. id is the instance the tool saw (instanceID), ""
// when it saw none: one that turns up now is the tool's, because the guard
// saw none just before the load. It returns the instance's id.
//
// It does not cut another client's request: a ready instance is unloaded
// only when idle, and a loading one is stopped only while nothing but the
// tool's own load waits for it. It leaves an instance with another id
// alone. When it cannot confirm within cleanupWait, the error says what to
// unload by hand.
func (l Loader) leaveNothing(ctx context.Context, profile, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupWait)
	defer cancel()
	last := "not looked at yet"
	for clear, lookNow := 0, false; ; {
		st, err := l.status(ctx)
		if err != nil {
			if clear = 0; ctx.Err() == nil {
				last = "the status cannot be read: " + err.Error()
			}
		} else if in := instanceOf(st, profile); in == nil && !queued(st, profile) {
			if clear++; id != "" || clear >= unseenReads {
				return id, nil
			}
			last = "not seen yet"
		} else {
			clear = 0
			if in != nil && id == "" {
				id = instanceID(in)
			}
			if in != nil && instanceID(in) != id {
				return id, fmt.Errorf("%s was loaded again since (%s, not %s, the instance this tool loaded): left as it is, because it may be another client's. If it is nobody's, unload it by hand: %s", profile, instanceID(in), id, byHand(profile))
			}
			send, force, why := unloadNow(in)
			last = why
			if send {
				if err := l.unloadOnce(ctx, profile, force); err != nil {
					last = why + ", and its unload failed: " + err.Error()
				} else if last = why + ", and still there after its unload"; !lookNow {
					lookNow = true
					continue // it may be gone already
				}
			}
		}
		lookNow = false
		if sleep(ctx, l.Poll) != nil {
			return id, fmt.Errorf("COULD NOT CONFIRM that %s is gone (%s). It may still be loaded, loading or queued. Look at GET /api/status, and if it is there unload it by hand: %s", profile, last, byHand(profile))
		}
	}
}

func byHand(profile string) string {
	return fmt.Sprintf("POST /api/unload {\"model\": %q}, with \"force\": true while it is loading", profile)
}

// unloadNow says whether to send an unload now for the instance in (nil:
// only queued), with force or not, and what the instance is doing. The
// scheduler refuses to unload a loading instance without force.
func unloadNow(in map[string]any) (send, force bool, why string) {
	if in == nil {
		return true, false, "queued"
	}
	fl, _ := num(in["in_flight"])
	wt, _ := num(in["waiters"])
	switch s := str(in["state"]); {
	case s == "stopping":
		return false, false, s
	case s == "starting" && wt <= 1: // the tool's own load is one waiter
		return true, true, "loading"
	case s == "starting":
		return false, false, fmt.Sprintf("loading, with %d request(s) waiting for it", wt)
	case fl > 0 || wt > 0:
		return false, false, fmt.Sprintf("%s, with %d request(s) in flight and %d waiting", s, fl, wt)
	default:
		return true, false, s
	}
}

func (l Loader) unloadOnce(ctx context.Context, profile string, force bool) error {
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	body := map[string]any{"model": profile}
	if force {
		body["force"] = true
	}
	return l.C.Do(ctx, "POST", "/api/unload", nil, nil, body, nil)
}

// status is one status read, bounded.
func (l Loader) status(ctx context.Context) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	return l.C.Status(ctx)
}

// send asks for a load of profile. refused: the scheduler answered that it
// does not load it. Any other error leaves open whether it does.
func (l Loader) send(ctx context.Context, profile string) (refused bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	err = l.C.Do(ctx, "POST", "/api/load", nil, nil, map[string]any{"model": profile}, nil)
	var ae *APIError
	return errors.As(err, &ae) && ae.Status >= 400 && ae.Status < http.StatusInternalServerError, err
}
