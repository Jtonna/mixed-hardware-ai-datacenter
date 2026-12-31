package scheduler

import (
	"errors"
	"strings"
	"testing"
)

// gateText is a closed load gate's error, as Pool.LoadGate gives it when
// the host program is another llama build.
const gateText = "the host program llama-server is llama build abc1234, but release 0.1.0 needs build a01665d30 on every member of a load"

func closeGate(h *harness) {
	h.c.loadGate = func() error { return errors.New(gateText) }
}

// Point 2 and 4: the gate covers the launches it covered before (kind
// llama loads, in startInstance) and no others. A script profile's generic
// launch, which the gate never checked, is still placed with the gate
// closed.
func TestLoadGate_ScriptProfilesUnchanged(t *testing.T) {
	h, _ := scriptHarness(t)
	closeGate(h)
	h.scripted("s", pinnedScript)
	w := h.request("s")
	h.advance(scriptReplan)
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
	if a, ok := h.peek(w); ok && a.err != nil {
		t.Fatalf("refused: %v", a.err)
	}
}
