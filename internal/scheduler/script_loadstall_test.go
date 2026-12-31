package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// A script's load that never gets ready ends at its ready timeout. It has no
// other limit: its upload is not measured, so the load stall rule
// (loadprogress.go) never applies to it.

func TestScriptLoad_NeverReadyEndsAtItsReadyTimeout(t *testing.T) {
	src := hostAndWorker(3000, 2000, 500) // ready_timeout_s = 90
	for _, tc := range []struct {
		name, src string
		limit     time.Duration
		text      string
	}{
		{"set by the script", src, 90 * time.Second, "load timeout (1m30s) passed"},
		{"the default when the script sets none", strings.Replace(src, ", ready_timeout_s = 90", "", 1), 10 * time.Minute, "load timeout (10m0s) passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := scriptHarness(t)
			h.autoExit = false
			h.scripted("m-a", tc.src)
			w := h.request("m-a")
			h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
			in, ch := h.inst("m-a"), h.child("m-a")
			h.advance(tc.limit - time.Second)
			h.pending(w)
			h.wantState("m-a", "starting")

			h.advance(2 * time.Second)
			if e := h.failed(w, http.StatusBadGateway, ReasonLoadFailed); !strings.Contains(e.Message, tc.text) {
				t.Fatalf("message %q, want %q in it", e.Message, tc.text)
			}
			h.wantState("m-a", "stopping")
			if ms := ch.stopModes(); len(ms) != 1 || ms[0] != stopGraceful {
				t.Fatal("the serving role was not told to stop")
			}
			evs := h.histTypes(history.TLoadFinished)
			if len(evs) != 1 || evs[0].Data["outcome"] != LoadFailed || evs[0].Data["reason"] != tc.text {
				t.Fatalf("loadFinished events %+v", evs)
			}
			if n := len(h.histTypes(history.TLoadStalled)); n != 0 {
				t.Fatalf("%d loadStalled events: a script's upload is not measured", n)
			}

			// the helper goes once the serving role has ended; both nodes are let go
			h.exitChild(in.iid, instance.ExitStatus{Code: -1, Signal: "terminated", Requested: true})
			h.step(evTick{})
			if len(h.wstops) != 1 || h.wstops[0].iid != in.iid {
				t.Fatalf("helper stops %+v", h.wstops)
			}
			h.settleAll()
			h.noInst("m-a")
			if h.c.ns("a").holder != "" || h.c.ns("d").holder != "" {
				t.Fatal("nothing left held")
			}
		})
	}
}

// The stop call to the serving role's agent is lost: its process may run on
// until its lease ends. Both nodes stay held until the agent reports the end,
// so nothing is placed there in the gap; then they are free.
func TestScriptLoad_NodesStayHeldUntilTheEndIsReported(t *testing.T) {
	h, _ := scriptHarness(t)
	h.autoExit = false // the stop has no effect: no exit is reported
	h.scripted("m-a", hostAndWorker(3000, 2000, 500))
	h.scripted("m-b", scriptOn("a", "chat", 1000, 0, "on_demand"))
	h.scripted("m-c", scriptOn("d", "chat", 1000, 0, "on_demand"))
	w := h.request("m-a")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	in := h.inst("m-a")
	h.advance(91 * time.Second)
	h.failed(w, http.StatusBadGateway, ReasonLoadFailed)

	launches := len(h.generics)
	b, c := h.request("m-b"), h.request("m-c")
	for range 60 { // longer than the lease and the agent's own stop wait
		h.advance(time.Second)
		h.viewChanged()
		if x, y := h.c.ns("a").holder, h.c.ns("d").holder; x != "m-a" || y != "m-a" {
			t.Fatalf("holders %q and %q in the gap, want m-a", x, y)
		}
	}
	h.wantState("m-a", "stopping")
	if len(h.generics) != launches || len(h.wstops) != 0 {
		t.Fatalf("%d launches and %d helper stops in the gap, want none", len(h.generics)-launches, len(h.wstops))
	}
	h.pending(b)
	h.pending(c)

	h.exitChild(in.iid, instance.ExitStatus{Code: -1, Reason: "lease_expired"})
	h.settleAll()
	h.noInst("m-a")
	for i := 0; i < 10 && len(h.generics) < launches+2; i++ {
		h.advance(time.Second)
		h.viewChanged()
	}
	if len(h.generics) != launches+2 || h.c.ns("a").holder != "m-b" || h.c.ns("d").holder != "m-c" {
		t.Fatalf("%d launches after the end, holders %q and %q, want m-b and m-c", len(h.generics)-launches, h.c.ns("a").holder, h.c.ns("d").holder)
	}
}
