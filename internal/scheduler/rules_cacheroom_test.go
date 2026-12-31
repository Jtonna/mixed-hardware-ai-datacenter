package scheduler

import (
	"testing"
)

// The scheduler keeps, per node, what the last load that became ready there
// was; a placement that prefers it uses it.
func TestLastLoad_KeptPerNode(t *testing.T) {
	h := fcrPair(t, nil, "b1")
	if got := h.c.lastFileOn("b"); got != "" {
		t.Fatalf("nothing loaded yet, but %q", got)
	}
	fcrLoad(h, "other") // another model was the last ready load
	if got := h.c.lastFileOn("b"); got != "script profile other" || h.firstChoice("m") != "a" {
		t.Fatalf("last load on b %q, m goes to %s", got, h.firstChoice("m"))
	}
	fcrLoad(h, "m") // this one was
	if got := h.c.lastFileOn("b"); got != "script profile m" || h.firstChoice("m") != "b" {
		t.Fatalf("last load on b %q, m goes to %s", got, h.firstChoice("m"))
	}
	if got := h.c.lastFileOn("a"); got != "" {
		t.Fatalf("a: %q, want nothing", got)
	}
}
