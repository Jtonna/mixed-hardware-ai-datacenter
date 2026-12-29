package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// The heartbeat tick's re-read holds the shared flag when a launch exits,
// but gives up without reading (a launch came between its check and its
// WhenIdle). The read after the exit must still happen: the free figures
// after a launch are not skipped.
func TestLaunchExitReadsWhenTheTickReReadGaveUp(t *testing.T) {
	var reads atomic.Int32
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			reads.Add(1)
			return []byte(devicesOut), nil
		}
	})
	e.start()
	e.waitReady()
	before := reads.Load()
	e.a.mu.Lock()
	e.a.devReread = true // the tick's goroutine, between its claim and its WhenIdle
	e.a.mu.Unlock()
	done := make(chan struct{})
	go func() { e.a.afterLaunchExit(); close(done) }()
	time.Sleep(200 * time.Millisecond)
	e.a.mu.Lock()
	e.a.devReread = false // WhenIdle found a launch: the tick's goroutine ends without a read
	e.a.mu.Unlock()
	agenttest.Eventually(t, 10*time.Second, "afterLaunchExit returned", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if r := reads.Load(); r != before+1 {
		t.Fatalf("%d device reads after the exit, want 1", r-before)
	}
}
