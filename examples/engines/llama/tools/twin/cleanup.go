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
	// cleanupWait is how long leaveNothing tries, once the twin is not
	// loading, before it says what to unload by hand.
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
// it withdraws it while queued, waits for a loading instance to be ready or
// to have failed, unloads it, and reads the status until neither is there.
// id is the instance the tool saw (instanceID), "" when it saw none. It
// returns the instance's id.
//
// It never cuts another client's request. Its unload is the plain one,
// which the scheduler refuses while the instance is loading or busy, so a
// request that joins after the status read is safe too. An instance with
// another id is left alone, and so is everything that is there once the
// tool's queued load was withdrawn. When no instance was seen and none was
// withdrawn (the load's answer was lost), one that turns up may be the
// tool's or another client's: it is unloaded only when it is idle.
//
// A loading instance gets as long as the test waits for a load (Wait), any
// other state cleanupWait. After that it stays, and the error says how to
// unload it by hand.
func (l Loader) leaveNothing(ctx context.Context, profile, id string) (string, error) {
	limit := time.Now().Add(cleanupWait)
	loadLimit := time.Now().Add(max(l.Wait, cleanupWait))
	last, seen := "not looked at yet", false // seen: the last read showed it
	withdrawn, loading := false, false
	for clear, lookNow := 0, false; ; {
		st, err := l.status(ctx)
		if err != nil {
			clear, seen, last = 0, false, "the status cannot be read: "+err.Error()
		} else if in := instanceOf(st, profile); in == nil && !queued(st, profile) {
			if clear++; id != "" || withdrawn || clear >= unseenReads {
				return id, nil
			}
			seen, last = false, "not seen yet"
		} else {
			clear, seen = 0, true
			if withdrawn {
				return id, fmt.Errorf("this tool's queued load of %s was withdrawn, and another client uses it now: left as it is. If it is nobody's, unload it by hand: %s", profile, byHand(profile))
			}
			if in != nil && id == "" {
				id = instanceID(in)
			}
			if in != nil && instanceID(in) != id {
				return id, fmt.Errorf("%s was loaded again since (%s, not %s, the instance this tool loaded): left as it is, because it may be another client's. If it is nobody's, unload it by hand: %s", profile, instanceID(in), id, byHand(profile))
			}
			if in != nil && str(in["state"]) == "starting" {
				loading, limit = true, loadLimit
			} else if loading {
				loading, limit = false, time.Now().Add(cleanupWait)
			}
			var send bool
			if send, last = unloadNow(in); send {
				var gone bool
				if gone, err = l.unloadOnce(ctx, profile); err != nil {
					last += ", and its unload failed: " + err.Error()
				} else {
					withdrawn = gone
					last += ", and still there after its unload"
					if !lookNow {
						lookNow = true
						continue // it may be gone already
					}
				}
			}
		}
		lookNow = false
		if time.Now().After(limit) || sleep(ctx, l.Poll) != nil {
			if seen {
				return id, fmt.Errorf("%s is LEFT as it is: %s. When nobody uses it, unload it by hand: %s", profile, last, byHand(profile))
			}
			return id, fmt.Errorf("COULD NOT CONFIRM that %s is gone (%s). It may still be loaded, loading or queued. Look at GET /api/status, and if it is there unload it by hand: %s", profile, last, byHand(profile))
		}
	}
}

func byHand(profile string) string {
	return fmt.Sprintf("POST /api/unload {\"model\": %q}", profile)
}

// unloadNow says whether to send an unload now for the instance in (nil:
// only queued), and what the instance is doing.
func unloadNow(in map[string]any) (send bool, why string) {
	if in == nil {
		return true, "queued"
	}
	fl, _ := num(in["in_flight"])
	wt, _ := num(in["waiters"])
	switch s := str(in["state"]); {
	case s == "stopping":
		return false, s
	case s == "starting" && wt <= 1: // the tool's own load is one waiter
		return false, "still loading"
	case s == "starting":
		return false, fmt.Sprintf("still loading, with %d request(s) waiting for it", wt)
	case fl > 0 || wt > 0:
		return false, fmt.Sprintf("in use (%s, with %d request(s) in flight and %d waiting)", s, fl, wt)
	default:
		return true, s
	}
}

// unloadOnce sends one plain unload. withdrawn: nothing was loaded, and no
// load of this tool is queued any more; what is queued or loaded from now
// on is another client's.
func (l Loader) unloadOnce(ctx context.Context, profile string) (withdrawn bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	var out map[string]any
	err = l.C.Do(ctx, "POST", "/api/unload", nil, nil, map[string]any{"model": profile}, &out)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Reason() == "queued" {
		return true, nil // only other clients' requests wait
	}
	return err == nil && str(out["msg"]) == "withdrawn", err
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
