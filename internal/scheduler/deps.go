package scheduler

import (
	"time"
)

// Clock is the time source of the scheduler. The core only calls Now; the
// runner uses AfterFunc to wake itself at the core's next deadline.
type Clock interface {
	Now() time.Time
	// AfterFunc calls f in its own goroutine once d has passed. The
	// returned function cancels the call if it has not happened yet.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

// RealClock is the wall clock.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now() }

// AfterFunc implements Clock.
func (RealClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// NeedInfo is a profile's memory need and where the figure comes from.
type NeedInfo struct {
	MiB    int
	Source NeedSource
}

// NeedSource says where a need comes from, in the words the messages and the
// plan use.
type NeedSource string

// NeedConfigured is a command profile's needs_mib.
const NeedConfigured NeedSource = "measured, needs_mib"
