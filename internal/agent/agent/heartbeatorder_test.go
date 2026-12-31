package agent

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// hookClock calls hook, when it is set, at each reading of the clock.
type hookClock struct {
	osx.Clock
	hook atomic.Pointer[func()] // atomic: the agent's goroutines read the clock too
}

func (c *hookClock) Now() time.Duration {
	if f := c.hook.Load(); f != nil {
		(*f)()
	}
	return c.Clock.Now()
}

// A device read that ends while a heartbeat is built must not give a
// heartbeat that says ready and lists no devices: the scheduler would have no
// memory figure for the node until the next one. The read ends (devices, then
// ready, as the pipeline does) right after the heartbeat copied the device
// list: Heartbeat asks for the launch's state after that, and the state of a
// launch reads the clock.
func TestHeartbeatNeverReadyWithoutItsDevices(t *testing.T) {
	e := newTenvWith(t, nil)
	clock := &hookClock{Clock: e.clock}
	e.deps.Clock = clock
	a, err := New(e.opt, e.deps)
	if err != nil {
		t.Fatal(err)
	}
	e.a = a
	e.start()
	e.waitReady()
	if w := e.do("POST", "/launch", workerReq("ln-1"), fromPotluck); w.Code != 202 {
		t.Fatalf("launch: %d %s", w.Code, w.Body)
	}
	e.stop() // the launch has ended but keeps its state; only this test builds heartbeats now

	// Back to before the first device read.
	a.mu.Lock()
	devs := append([]agentproto.Device{}, a.devs...)
	a.devs, a.pipelineOK = nil, false
	seq := a.seq
	a.mu.Unlock()
	if len(devs) == 0 {
		t.Fatal("set-up: the node read no devices")
	}
	var ended atomic.Bool
	readEnds := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.seq != seq && !ended.Swap(true) { // the heartbeat has its copy of the list
			a.devs, a.pipelineOK = devs, true
		}
	}
	clock.hook.Store(&readEnds)
	hb := a.Heartbeat()
	if !ended.Load() {
		t.Fatal("set-up: the device read did not end while the heartbeat was built")
	}
	if hb.ProgramsReady && len(hb.Devices) == 0 {
		t.Fatal("the heartbeat says ready and lists no devices")
	}
	if hb = a.Heartbeat(); !hb.ProgramsReady || len(hb.Devices) != len(devs) {
		t.Fatalf("the next heartbeat: ready %v, %d devices; want ready with %d", hb.ProgramsReady, len(hb.Devices), len(devs))
	}
}
