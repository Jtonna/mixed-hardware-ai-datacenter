package scheduler

import (
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A node paused (or become unplaced) after it was claimed for a waiting
// request, while the victims are still stopping, breaks the claim: the request
// is planned again and the load does not go to that node. Before, step 5
// checked eligibility and tiers only, so the paused node still got the load.
func TestClaimPause_PauseAfterClaimBreaksTheClaim(t *testing.T) {
	for _, why := range []string{UnplacedPaused, UnplacedProgramsNotReady} {
		t.Run(why, func(t *testing.T) {
			h := fleetHarness(t).nodes(smallNode("a", 2, 13000))
			h.autoExit = false
			h.placed("first", 3000)
			h.placed("other", 11000, onNodes("a"))
			h.release(h.ready("first"))
			h.view.modify("a", func(n *core.Node) { n.FreeMiB = 10000 })
			h.viewChanged()
			h.advance(31 * time.Second) // past min_hold

			wo := h.request("other")
			h.wantState("first", "stopping")
			h.wantClaim("other", "a")
			h.pending(wo)

			// The node is paused while first is still stopping.
			if why == UnplacedPaused {
				h.view.modify("a", func(n *core.Node) { n.Paused = true })
			} else {
				h.view.setUnplaced("a", why)
			}
			h.viewChanged()
			h.noClaim("other")
			h.pending(wo)

			// first exits and the node settles: other is not started on a.
			h.view.modify("a", func(n *core.Node) { n.FreeMiB = 13000 })
			h.exitChild(h.inst("first").iid, instanceExit(0))
			h.step(evTick{})
			h.advance(5 * time.Second)
			h.pending(wo)
			h.noClaim("other")
			h.wantState("other", "absent")
			if len(h.generics) != 1 {
				t.Fatalf("%d launches, want first's only", len(h.generics))
			}

			// Unpaused: the request is planned again and starts on a.
			if why == UnplacedPaused {
				h.view.modify("a", func(n *core.Node) { n.Paused = false })
			} else {
				h.view.setUnplaced("a", "")
			}
			h.viewChanged()
			h.advance(time.Second)
			h.wantState("other", "starting")
			h.pending(wo)
		})
	}
}
