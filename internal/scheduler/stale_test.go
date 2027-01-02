package scheduler

import (
	"testing"
	"time"
)

// A built core holds the stale limit (with 0 every view would count as stale
// and no remote node would be used) and loses a silent node at once.
func TestNewCore_ViewLimits(t *testing.T) {
	clk := newFakeClock()
	c := newCore(testConfig(), clk, newFakeView(clk), nil)
	if c.staleAfter != 60*time.Second {
		t.Fatalf("stale limit %v, want 60s", c.staleAfter)
	}
	if c.nodeLossAfter() != 0 {
		t.Fatalf("node loss after %v, want at once", c.nodeLossAfter())
	}
}
