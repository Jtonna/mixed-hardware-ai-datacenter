package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Node d has registered (again) and its first heartbeat has not come: the
// pool's view has no device figures for it yet (FreeUnknown, TotalMiB 0)
// while the tier's headroom is set, and the pool says its first report is
// awaited (no MemAvailable, no devices yet). See #86.
func registeredNoReport(h *harness, sv *scriptView) (core.Node, EngineNodeFacts) {
	d, _ := h.view.get("d")
	df := sv.facts["d"]
	h.view.modify("d", func(n *core.Node) { n.FreeUnknown, n.TotalMiB, n.FreeMiB, n.HeadroomMiB = true, 0, 0, 256 })
	f := df
	f.MemAvailableMiB, f.Devices, f.AwaitingFirstReport = 0, nil, true
	sv.facts["d"] = f
	h.viewChanged()
	return d, df
}

// firstReport: the heartbeat with the node's figures comes.
func firstReport(h *harness, sv *scriptView, d core.Node, df EngineNodeFacts) {
	sv.facts["d"] = df
	h.view.set(d)
	h.viewChanged()
}

// A script request for a node whose first report has not come waits, and
// is served once the figures come.
func TestNodeFigures_ScriptWaitsForTheFirstReport(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", pinnedScript)
	d, df := registeredNoReport(h, sv)
	w := h.request("s")
	h.pending(w)
	if launchedOn(h, "d") {
		t.Fatal("launched on d before its figures came")
	}
	if e := h.entry("s"); !strings.Contains(e.held.text, "node d has registered and has not reported its memory figures yet") {
		t.Fatalf("entry waits on %q, want node d's first report", e.held.text)
	}
	firstReport(h, sv, d, df)
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d after its figures came\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
}

// In the same window, a kind llama profile forcing node d and a script
// profile naming it both wait; neither is refused.
func TestNodeFigures_LlamaAndScriptSideBySide(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", pinnedScript)
	h.llama("m", 2000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
	registeredNoReport(h, sv)
	ws := h.request("s")
	wm := h.request("m")
	h.pending(ws)
	h.pending(wm)
}

// A node that has reported and has no device: a role that needs device
// memory is refused at once, as before the first report was told apart.
func TestNodeFigures_DeviceRoleOnANodeThatReportedNoDevice(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", pinnedScript)
	h.view.modify("d", func(n *core.Node) { n.FreeUnknown, n.TotalMiB, n.FreeMiB, n.HeadroomMiB = true, 0, 0, 256 })
	f := sv.facts["d"]
	f.Devices = nil // reported: MemAvailable, no device
	sv.facts["d"] = f
	h.viewChanged()
	w := h.request("s")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
	if !strings.Contains(e.Message, "can never fit node d") {
		t.Fatalf("%s", e.Message)
	}
}

// A heartbeat that carried nothing else (no boot id, no available memory,
// no device) is still the node's report: a device role is refused at once.
func TestNodeFigures_AnEmptyReportIsAReport(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", pinnedScript)
	registeredNoReport(h, sv)
	f := sv.facts["d"]
	f.AwaitingFirstReport = false
	sv.facts["d"] = f
	h.viewChanged()
	w := h.request("s")
	h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
}

// A role with no device memory need waits on a node whose first report has
// not come too, and is served once it comes.
func TestNodeFigures_RAMOnlyRoleWaitsForTheFirstReport(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", strings.Replace(pinnedScript, "device_mib = 2000, ram_mib = 500", "device_mib = 0, ram_mib = 500", 1))
	d, df := registeredNoReport(h, sv)
	w := h.request("s")
	h.pending(w)
	if launchedOn(h, "d") {
		t.Fatal("launched on d before its figures came")
	}
	if e := h.entry("s"); !strings.Contains(e.held.text, "node d has registered and has not reported its memory figures yet") {
		t.Fatalf("entry waits on %q, want node d's first report", e.held.text)
	}
	firstReport(h, sv, d, df)
	if !launchedOn(h, "d") {
		t.Fatalf("no launch on d after its figures came\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
}

// When the first report never comes, the client gets queue_timeout's
// answer, 503 cluster busy naming the wait, as a kind llama request does.
func TestNodeFigures_QueueTimeoutEndOfTheWait(t *testing.T) {
	h, sv := scriptHarness(t)
	h.cfg.Defaults.QueueTimeout = 30 * time.Second
	h.scripted("s", pinnedScript)
	h.llama("m", 2000, func(p *core.Profile) { p.ForceNodes = []string{"d"} })
	registeredNoReport(h, sv)
	ws := h.request("s")
	wm := h.request("m")
	h.advance(29 * time.Second)
	h.pending(ws)
	h.pending(wm)
	h.advance(2 * time.Second)
	e := h.failed(ws, http.StatusServiceUnavailable, ReasonClusterBusy)
	if !strings.Contains(e.Message, "within queue_timeout: node d has registered and has not reported its memory figures yet") {
		t.Fatalf("script answer %q", e.Message)
	}
	h.failed(wm, http.StatusServiceUnavailable, ReasonClusterBusy)
}
