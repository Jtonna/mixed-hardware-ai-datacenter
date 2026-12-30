package scheduler

import (
	"strings"
	"testing"
)

// queuedFiles names the files of a queued request's script plan, and only
// while there is a plan and it is queued.
func TestQueuedFiles(t *testing.T) {
	h, sv := scriptHarness(t)
	f := sv.facts["d"]
	f.MemAvailableMiB = 1500 // short: the request waits
	sv.facts["d"] = f
	h.scripted("q", strings.Replace(scriptOn("d", "chat", 2000, 2000, "on_demand"), "    e = ", "    files.path(\"m/w.bin\")\n    e = ", 1))
	h.viewChanged()
	if q := h.c.queuedFiles(); len(q) != 0 {
		t.Fatalf("before any request: %v", q)
	}
	h.holdScripts = true
	h.pending(h.request("q"))
	if q := h.c.queuedFiles(); len(q) != 0 {
		t.Fatalf("no plan yet: %v", q)
	}
	h.holdScripts = false
	ef := h.heldScripts[0]
	h.heldScripts = nil
	h.step(h.runScript(ef))
	if q := h.c.queuedFiles(); len(q) != 1 || len(q["q"]) != 1 || q["q"][0] != "m/w.bin" {
		t.Fatalf("queued: %v", q)
	}
}
