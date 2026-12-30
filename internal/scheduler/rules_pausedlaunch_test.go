package scheduler

import (
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A worker launch the agent refuses as "paused" is not a failed load: the node
// takes no new load for a moment (pausedRefusalHold), the request stays
// queued and is planned again, and the profile is not backed off.
func TestPausedLaunchRefusalPlansAgain(t *testing.T) {
	h := agentsPair(t)
	h.view.set(laptop("c", 7000))
	h.placed("m", 9000, onNodes("a", "b", "c"), splitAs(1, 1, 1)) // two launches besides the serving role
	w := h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonPaused, Message: "the node is paused"})
	h.pending(w)
	h.wantState("m", "absent")
	if _, on := h.c.backoffActive("m"); on {
		t.Fatal("the profile was backed off")
	}
	if len(h.wstops) != 1 {
		t.Fatalf("the other launches are stopped: %+v", h.wstops)
	}
	h.mustLog("worker launch refused: the node's agent still believes it is paused; planning again", "node", core.NodeID("b"))
	n := len(h.wlaunches)
	h.advance(pausedRefusalHold - time.Second)
	if len(h.wlaunches) != n {
		t.Fatal("tried again before the hold ended")
	}
	h.advance(2 * time.Second)
	if len(h.wlaunches) != n+1 {
		t.Fatalf("not tried again after the hold: %d launches", len(h.wlaunches))
	}
	h.launched(WorkerResult{LaunchIDs: map[core.NodeID]string{"b": "l-b", "c": "l-c"}})
	h.healthy("m")
	h.granted(w)
}

// While an unpause has not reached the agent the pool lists the node as
// paused: the request waits, and is placed once the node is listed unpaused.
func TestUnpausePendingNodeIsNotPlaced(t *testing.T) {
	h := agentsPair(t)
	h.view.modify("a", func(n *core.Node) { n.Paused, n.UnpausePending = true, true })
	h.viewChanged()
	w := h.request("m")
	h.pending(w)
	if len(h.wlaunches) != 0 {
		t.Fatal("placed on a paused node")
	}
	h.view.modify("a", func(n *core.Node) { n.Paused, n.UnpausePending = false, false })
	h.viewChanged()
	if len(h.wlaunches) != 1 {
		t.Fatalf("%d launches after the unpause reached the agent", len(h.wlaunches))
	}
	h.launched(readyIDs())
	h.healthy("m")
	h.granted(w)
}

// A worker launch the agent refuses as "reading_devices" (it reads its
// devices again after an abandoned read, which may hang as well) is not a
// failed load either: no 502, no backoff, no quarantine; the node takes no
// new load for devicesReadHold and the request is planned again.
func TestReadingDevicesLaunchRefusalPlansAgain(t *testing.T) {
	h := agentsPair(t)
	w := h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonReadingDevices, Message: "reading the devices again after an abandoned read"})
	h.pending(w)
	h.wantState("m", "absent")
	if _, on := h.c.backoffActive("m"); on {
		t.Fatal("the profile was backed off")
	}
	h.mustLog("worker launch refused: the node's agent is reading its devices; planning again", "node", core.NodeID("b"))
	n := len(h.wlaunches)
	h.advance(devicesReadHold - time.Second)
	if len(h.wlaunches) != n {
		t.Fatal("tried again before the hold ended")
	}
	h.advance(2 * time.Second)
	if len(h.wlaunches) != n+1 {
		t.Fatalf("not tried again after the hold: %d launches", len(h.wlaunches))
	}
	h.launched(readyIDs())
	h.healthy("m")
	h.granted(w)
}

// A refusal word the scheduler does not know is still a failed load (502,
// backoff): only paused and reading_devices are planned again.
func TestUnknownLaunchRefusalStillFailsTheLoad(t *testing.T) {
	h := agentsPair(t)
	w := h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: "some_new_word", Message: "a word from a newer agent"})
	h.failed(w, 502, ReasonLoadFailed)
	if _, on := h.c.backoffActive("m"); !on {
		t.Fatal("the profile was not backed off")
	}
}
