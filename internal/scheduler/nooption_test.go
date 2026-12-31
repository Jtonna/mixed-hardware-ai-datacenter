package scheduler

import (
	"testing"
	"time"
)

// Without a drain request the eviction drain is as before: a busy victim
// drains, returns to ready when the claim drops, and a ready model whose
// runs end stays loaded; a victim whose runs end stops for its claimant.
func TestDrain_NoOptionChangesNothing(t *testing.T) {
	h := twoBig(t, onNodes("a"))
	h.autoExit = false
	g := h.ready("big")
	w := h.request("other")
	h.advance(61 * time.Second)
	h.wantState("big", "draining")
	if in := h.inst("big"); in.drain || in.victimOf != "other" {
		t.Fatalf("victim %+v", in)
	}
	h.cancel(w) // the claim drops: the victim admits again
	h.wantState("big", "ready")
	h.release(g)
	h.wantState("big", "ready") // runs ended, nothing asked it to go
	if st := h.c.instStatus(h.inst("big")); st.Drain || st.DrainEtaS != nil {
		t.Fatalf("status %+v", st)
	}
	g = h.granted(h.request("big"))
	h.request("other")
	h.advance(61 * time.Second)
	h.wantState("big", "draining")
	h.release(g)
	h.wantState("big", "stopping")
	if r := h.inst("big").stopReason; r != "evicted for other" {
		t.Fatalf("stop reason %q", r)
	}
}
