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
