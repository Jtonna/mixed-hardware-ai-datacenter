package scheduler

import (
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// spinWindow is the span the reading_devices count tests run over: three
// hold periods, stepped every millisecond (a scheduler that tried again at
// once would try thousands of times).
const spinWindow = 3 * devicesReadHold

// passesPerHold fails when n tries over spinWindow exceed the first try
// plus one after each hold period.
func passesPerHold(t *testing.T, what string, n int) {
	t.Helper()
	if n > 1+int(spinWindow/devicesReadHold) {
		t.Fatalf("%d %s over %v (hold %v), want at most one per hold period", n, what, spinWindow, devicesReadHold)
	}
	t.Logf("%d %s over %v (hold %v)", n, what, spinWindow, devicesReadHold)
}

// Worker launches the agent refuses reading_devices on every try are tried
// at most once per hold period.
func TestReadingDevicesWorkerRefusalDoesNotSpin(t *testing.T) {
	h := agentsHarness(t)
	h.request("m")
	start, answered := h.c.now, 0
	for h.c.now.Before(start.Add(spinWindow)) {
		if len(h.wlaunches) > answered {
			answered = len(h.wlaunches)
			h.launched(WorkerResult{Node: "a", Reason: agentproto.ReasonReadingDevices, Message: "the agent is restarting for an update; try again in a moment"})
		}
		h.advance(time.Millisecond)
	}
	passesPerHold(t, "worker launches", len(h.wlaunches))
}

// Host launches the agent refuses reading_devices on every try are tried at
// most once per hold period.
func TestReadingDevicesHostRefusalDoesNotSpin(t *testing.T) {
	h := hostHarness(t)
	h.request("m")
	start, answered, hosts := h.c.now, 0, 0
	for h.c.now.Before(start.Add(spinWindow)) {
		if len(h.wlaunches) > answered {
			answered = len(h.wlaunches)
			hosts++
			h.hostFail = &LaunchRefused{Node: "a", Reason: agentproto.ReasonReadingDevices, Message: "the agent is restarting for an update; try again in a moment",
				Text: "the agent of a refused the host launch: reading_devices: the agent is restarting for an update; try again in a moment"}
			h.workersUp()
			if h.hostFail != nil {
				t.Fatal("the host was not started after its workers came up")
			}
		}
		h.advance(time.Millisecond)
	}
	passesPerHold(t, "host launches", hosts)
}

// Generic launches (a script's serving role) the agent refuses
// reading_devices on every try are tried at most once per hold period.
func TestReadingDevicesGenericRefusalDoesNotSpin(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	arm := func() {
		h.hostFail = &LaunchRefused{Node: "a", Reason: agentproto.ReasonReadingDevices, Message: "the agent is restarting for an update; try again in a moment",
			Text: "the agent of a refused the launch of fake/b1: reading_devices: the agent is restarting for an update; try again in a moment"}
	}
	arm()
	h.request("s")
	start := h.c.now
	for h.c.now.Before(start.Add(spinWindow)) {
		if h.hostFail == nil {
			arm()
		}
		h.advance(time.Millisecond)
	}
	passesPerHold(t, "generic launches", len(h.generics))
}
