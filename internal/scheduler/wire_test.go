package scheduler

import (
	"strings"
	"testing"
)

// A script plan's request_defaults and usage mapping reach the request
// that instance serves (the grant; the Lease copies them, and the e2e
// test sees them applied), and the plan view shows them;
// a plan without them grants neither.
func TestScript_GrantCarriesRequestDefaultsAndUsage(t *testing.T) {
	h, _ := scriptHarness(t)
	src := strings.Replace(scriptOn("a", "chat", 4000, 500, "on_demand"), `ready_timeout_s = 120)`,
		`ready_timeout_s = 120,
                request_defaults = {"/stream_options/include_usage": True},
                usage = {"decode_tps": "/timings/predicted_per_second"})`, 1)
	h.scripted("s", src)
	w := h.request("s")
	h.healthy("s")
	gr := h.granted(w)
	if gr.Wire.defaults == nil || gr.Wire.usage == nil || !gr.Wire.defaults.Map()["/stream_options/include_usage"] {
		t.Fatalf("%+v", gr.Wire)
	}
	v := h.c.instScriptView(h.inst("s"))
	if !v.RequestDefaults["/stream_options/include_usage"] || v.Usage["decode_tps"][0] != "/timings/predicted_per_second" || len(v.Usage) != 7 {
		t.Fatalf("%+v", v)
	}
	h.release(gr)
	h.unloadNow("s")

	h, _ = scriptHarness(t)
	h.scripted("plain", scriptOn("a", "chat", 4000, 500, "on_demand"))
	w = h.request("plain")
	h.healthy("plain")
	gr = h.granted(w)
	if gr.Wire != (wire{}) {
		t.Fatalf("%+v", gr.Wire)
	}
	if v := h.c.instScriptView(h.inst("plain")); v.RequestDefaults != nil || v.Usage != nil {
		t.Fatalf("%+v", v)
	}
}
