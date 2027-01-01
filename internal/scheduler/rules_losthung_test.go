package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A node that is lost ends its instance at once, and worker health must keep
// tracking it as hung until it is seen online again.

// lostHarness has "m" ready on nodes a and b, and a live view.
func lostHarness(t *testing.T) *harness {
	t.Helper()
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000), smallNode("b", 4, 15000))
	h.placed("m", 8000, onNodes("a", "b"), splitAs(1, 1), func(p *core.Profile) { p.TTL = ptrDur(0) })
	h.release(h.ready("m"))
	h.wantState("m", "ready")
	return h
}

func TestNodeLoss_KeepsTrackingTheNodeAsHungUntilItIsBack(t *testing.T) {
	h := lostHarness(t)
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.wantState("m", "absent") // node loss ends the instance
	h.wantHealth("a", HealthHung)
	if !h.c.quarantined("a") || h.c.quarantined("b") {
		t.Fatal("a must be quarantined, b not")
	}
	h.advance(31 * time.Second)
	got := h.wantHealth("a", HealthHung)
	if got.Channels.Heartbeat != ChanSilent || got.Channels.Upload != ChanUnknown || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	if got.SilentForS["heartbeat"] < 29 {
		t.Fatalf("silent_for_s %+v: the episode starts when the node went missing", got.SilentForS)
	}
	if h.nodeHealth("b") != nil && h.nodeHealth("b").State != HealthOK {
		t.Fatalf("b: %+v", h.nodeHealth("b"))
	}
	// CR-9 review, B8: node loss is logged as node loss, not as a hung worker.
	if w := h.logs.find("worker hung", "node", "a"); len(w) != 0 {
		t.Fatalf("node loss logged as worker hung %d times", len(w))
	}
	if w := h.logs.find("worker node lost; kept as hung until it is back", "node", "a"); len(w) != 1 {
		t.Fatalf("node loss logged %d times", len(w))
	}
	if q := h.logs.find("node quarantined", "node", "a"); len(q) != 1 || !strings.Contains(fmt.Sprint(q[0].Attrs["err"]), "node lost") ||
		strings.Contains(fmt.Sprint(q[0].Attrs["err"]), "worker hung") {
		t.Fatalf("quarantine records %+v", q)
	}
	// Still tracked, with no instance using it, for as long as it stays gone.
	h.advance(10 * time.Minute)
	h.wantHealth("a", HealthHung)
	if h.logs.find("worker health no longer tracked") != nil {
		t.Fatal("tracking dropped while the node is still gone")
	}
	// The node comes back: recovered is logged with the duration, state clears.
	h.view.modify("a", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	w := h.logs.find("worker recovered", "node", "a")
	if len(w) != 1 || w[0].Level.String() != "INFO" || w[0].Attrs["hung_for"] == nil {
		t.Fatalf("recovered log %+v", w)
	}
	h.advance(time.Second)
	if got := h.nodeHealth("a"); got != nil {
		t.Fatalf("health %+v, want cleared", got)
	}
}

func TestNodeLoss_SendsNothingButStillShowsHung(t *testing.T) {
	h := lostHarness(t)
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(40 * time.Second)
	h.wantState("m", "absent")
	h.wantHealth("a", HealthHung)
	h.advance(20 * time.Minute)
	if ps := h.rposter.all(); len(ps) != 0 {
		t.Fatalf("%d recovery posts, want none", len(ps))
	}
}

func TestNodeLoss_NodeAbsentFromTheViewIsShownHung(t *testing.T) {
	h := lostHarness(t)
	h.view.remove("a")
	h.viewChanged()
	h.advance(40 * time.Second)
	h.wantState("m", "absent")
	h.wantHealth("a", HealthHung)
	h.view.set(smallNode("a", 2, 15000))
	h.viewChanged()
	h.advance(time.Second)
	if got := h.nodeHealth("a"); got != nil && got.State == HealthHung {
		t.Fatalf("still hung: %+v", got)
	}
}

func TestNodeLoss_StaleViewDoesNotDecideItIsBack(t *testing.T) {
	h := lostHarness(t)
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(40 * time.Second)
	h.wantHealth("a", HealthHung)
	h.view.stale() // no bytes arrive: after stale_after (60 s) the view is not live
	h.advance(65 * time.Second)
	h.wantHealth("a", HealthHung)
	h.view.modify("a", func(n *core.Node) { n.Online = true })
	h.viewChanged()
	h.advance(5 * time.Second)
	h.wantHealth("a", HealthHung) // the return is not believed on a stale view
	h.view.fresh()
	h.advance(time.Second)
	if got := h.nodeHealth("a"); got != nil && got.State == HealthHung {
		t.Fatalf("still hung: %+v", got)
	}
}
