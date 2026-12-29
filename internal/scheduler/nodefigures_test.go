package scheduler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Node d has registered (again) and its first heartbeat has not come: the
// pool's view has no device figures for it yet (FreeUnknown, TotalMiB 0)
// while the tier's headroom is set, and its agent has reported nothing
// (no MemAvailable, no devices). See #86.
func registeredNoReport(h *harness, sv *scriptView) (core.Node, EngineNodeFacts) {
	d, _ := h.view.get("d")
	df := sv.facts["d"]
	h.view.modify("d", func(n *core.Node) { n.FreeUnknown, n.TotalMiB, n.FreeMiB, n.HeadroomMiB = true, 0, 0, 256 })
	f := df
	f.MemAvailableMiB, f.Devices = 0, nil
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

// A node that has reported and has no device: a role with system memory
// only still fits (its device need is 0).
func TestNodeFigures_RAMOnlyRoleOnADevicelessNodeFits(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", strings.Replace(pinnedScript, "device_mib = 2000, ram_mib = 500", "device_mib = 0, ram_mib = 500", 1))
	h.view.modify("d", func(n *core.Node) { n.FreeUnknown, n.TotalMiB, n.FreeMiB, n.HeadroomMiB = true, 0, 0, 256 })
	f := sv.facts["d"]
	f.Devices = nil // reported: MemAvailable, no device
	sv.facts["d"] = f
	h.viewChanged()
	w := h.request("s")
	if a, ok := h.peek(w); ok {
		t.Fatalf("answered: %+v", a.err)
	}
	if !launchedOn(h, "d") {
		t.Fatalf("a RAM-only role was not launched on a node without a device (held %q, plan %q)\ntrace:\n%s", h.entry("s").held.text, h.c.dryPlan("s").Reason, strings.Join(h.trace, "\n"))
	}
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

// A heartbeat that carried only the boot id (no available memory, no
// device) still counts as the node's report: a device role is refused.
func TestNodeFigures_BootIDAloneCountsAsAReport(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", pinnedScript)
	registeredNoReport(h, sv)
	h.view.modify("d", func(n *core.Node) { n.BootID = "boot-1" })
	h.viewChanged()
	w := h.request("s")
	h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
}

// Device figures in the view count as the node's report: a device role
// larger than the device is refused, whatever else the facts hold.
func TestNodeFigures_DeviceFiguresCountAsAReport(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", strings.Replace(pinnedScript, "device_mib = 2000", "device_mib = 9000", 1))
	f := sv.facts["d"]
	f.MemAvailableMiB = 0
	sv.facts["d"] = f
	w := h.request("s")
	h.failed(w, http.StatusServiceUnavailable, ReasonDoesNotFit)
}
