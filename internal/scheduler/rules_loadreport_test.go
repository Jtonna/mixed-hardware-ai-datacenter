package scheduler

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The structured load report: a `load` object on a loading instance and
// `recent_loads` with the outcome of finished attempts (design 7.6a).

const mib = 1 << 20

const (
	addrA = "192.0.2.2:50052"
	addrB = "192.0.2.4:50052"
)

// twoNodes loads "m" onto nodes a and b and returns the harness with the
// serving role running.
func twoNodes(t *testing.T) *harness {
	t.Helper()
	h := fleetHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.placed("m", 8000, onNodes("a", "b"), splitAs(1, 1))
	h.request("m")
	h.wantState("m", "starting")
	h.wantNodes("m", "a", "b")
	return h
}

func (h *harness) report(profile string) *LoadReport {
	h.t.Helper()
	for _, r := range h.c.runningList() {
		if r.Profile == profile {
			return r.Load
		}
	}
	h.t.Fatalf("%s is not running", profile)
	return nil
}

func TestLoadReport_SessionIDIsStableAndUnique(t *testing.T) {
	h := twoNodes(t)
	r1 := h.report("m")
	h.advance(20 * time.Second)
	r2 := h.report("m")
	if r1 == nil || r1.SessionID == "" || r1.SessionID != r2.SessionID {
		t.Fatalf("session ids %v / %v: want one stable value", r1, r2)
	}
	if r1.StartedAt != h.inst("m").sessionAt.UnixMilli() || r1.StartedAt == 0 {
		t.Fatalf("started_at = %d", r1.StartedAt)
	}
	near(t, "elapsed_s", &r2.ElapsedS, 20, 0.5)
	// A second attempt of the same profile has a different id.
	h.step(evUnload{profile: "m", force: true})
	h.advance(time.Hour)
	h.request("m")
	h.wantState("m", "starting")
	if r3 := h.report("m"); r3 == nil || r3.SessionID == r1.SessionID {
		t.Fatalf("second attempt reused %q", r1.SessionID)
	}
}

// A restart restarts the instance counter, so the start time must tell two
// attempts with the same instance id apart.
func TestLoadReport_SessionIDDiffersAcrossRestarts(t *testing.T) {
	a, b := sessionID(time.UnixMilli(1000), 1), sessionID(time.UnixMilli(2000), 1)
	if a == b || a != sessionID(time.UnixMilli(1000), 1) {
		t.Fatalf("session ids %q and %q", a, b)
	}
}

func TestLoadReport_NoReportBeforeTheChildRuns(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.autoStart = false
	h.placed("m", 8000)
	h.request("m")
	if r := h.report("m"); r != nil {
		t.Fatalf("report before the start: %+v", r)
	}
	h.completeStarts()
	h.healthy("m")
	if r := h.report("m"); r != nil {
		t.Fatalf("report on a ready instance: %+v", r)
	}
}

func TestLoadReport_LocalOnlyLoadHasNoUploadFields(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("m", 4000)
	h.request("m")
	h.advance(12 * time.Second)
	r := h.report("m")
	if r == nil || r.SessionID == "" || r.BytesTotal != nil || r.BytesSent != nil || r.Progress != nil || r.EtaS != nil || r.Source != nil || len(r.Workers) != 0 {
		t.Fatalf("report %+v", r)
	}
	if r.Workers == nil {
		t.Fatal("workers is nil: it must be an empty list")
	}
	near(t, "elapsed_s", &r.ElapsedS, 12, 0.5)
}

func TestLoadReport_StatusCarriesTheSameReport(t *testing.T) {
	h := twoNodes(t)
	h.advance(5 * time.Second)
	st := h.loadStatus("m")
	if st.Load == nil || st.Load.SessionID != h.report("m").SessionID || len(st.Load.Workers) != 0 {
		t.Fatalf("status load %+v", st.Load)
	}
	h.healthy("m")
	if h.loadStatus("m").Load != nil || h.report("m") != nil {
		t.Fatal("a ready instance still has a load report")
	}
}

// ---- recent_loads ----

func (h *harness) recent() []LoadOutcome { return h.c.recentLoads() }

func TestRecentLoads_ReadyAttempt(t *testing.T) {
	h := twoNodes(t)
	id := h.report("m").SessionID
	h.advance(215 * time.Second)
	h.healthy("m")
	got := h.recent()
	if len(got) != 1 {
		t.Fatalf("recent %+v", got)
	}
	o := got[0]
	if o.SessionID != id || o.Model != "m" || o.Outcome != "ready" || o.Reason != "" ||
		len(o.Workers) != 0 || o.FinishedAt != h.clk.Now().UnixMilli() {
		t.Fatalf("outcome %+v", o)
	}
	near(t, "load_s", &o.LoadS, 215, 0.5)
	if st := h.c.statusDoc(); len(st.RecentLoads) != 1 || st.RecentLoads[0].SessionID != id {
		t.Fatalf("status recent_loads %+v", st.RecentLoads)
	}
}

func TestRecentLoads_FailedWhenTheChildExitsDuringLoad(t *testing.T) {
	h := twoNodes(t)
	h.advance(10 * time.Second)
	h.exit("m", 1)
	got := h.recent()
	if len(got) != 1 || got[0].Outcome != "failed" || !strings.Contains(got[0].Reason, "exited") {
		t.Fatalf("recent %+v", got)
	}
	near(t, "load_s", &got[0].LoadS, 10, 0.5)
}

func TestRecentLoads_FailedOnLoadTimeout(t *testing.T) {
	h := twoNodes(t)
	h.advance(h.inst("m").loadTimeout + time.Second)
	got := h.recent()
	if len(got) != 1 || got[0].Outcome != "failed" || !strings.Contains(got[0].Reason, "timeout") {
		t.Fatalf("recent %+v", got)
	}
}

func TestRecentLoads_CancelledByUnload(t *testing.T) {
	h := twoNodes(t)
	h.step(evUnload{profile: "m", force: true})
	h.advance(time.Second)
	got := h.recent()
	if len(got) != 1 || got[0].Outcome != "cancelled" || got[0].Reason == "" {
		t.Fatalf("recent %+v", got)
	}
}

func TestRecentLoads_CancelledByShutdown(t *testing.T) {
	h := twoNodes(t)
	h.step(evShutdown{})
	h.advance(time.Second)
	got := h.recent()
	if len(got) != 1 || got[0].Outcome != "cancelled" || !strings.Contains(got[0].Reason, "shutting down") {
		t.Fatalf("recent %+v", got)
	}
}

func TestRecentLoads_RefusedLoadsDoNotAppearAndTheListIsNeverNil(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 99999, onNodes("a"))
	h.failed(h.request("m"), http.StatusServiceUnavailable, ReasonDoesNotFit)
	if got := h.recent(); len(got) != 0 {
		t.Fatalf("a refused load shows up: %+v", got)
	}
	if st := h.c.statusDoc(); st.RecentLoads == nil {
		t.Fatal("recent_loads must be an empty list, not nil")
	}
}

func TestRecentLoads_NewestFirstAndExpireAfterRetention(t *testing.T) {
	if RecentLoadRetention != 120*time.Second {
		t.Fatalf("retention = %v", RecentLoadRetention)
	}
	h := fleetHarness(t).nodes(gpuNode(7000))
	h.placed("m", 4000)
	h.request("m")
	h.healthy("m")
	first := h.recent()[0].SessionID
	h.step(evUnload{profile: "m", force: true})
	h.advance(time.Minute) // node settled
	h.request("m")
	h.exit("m", 2)
	got := h.recent()
	if len(got) != 2 || got[0].Outcome != "failed" || got[1].SessionID != first || got[1].Outcome != "ready" {
		t.Fatalf("recent %+v", got)
	}
	h.advance(RecentLoadRetention - 30*time.Second) // the ready one is now over 120 s old, the failed one is not
	if got := h.recent(); len(got) != 1 || got[0].Outcome != "failed" {
		t.Fatalf("after the older one's retention: %+v", got)
	}
	h.advance(RecentLoadRetention)
	if got := h.recent(); len(got) != 0 {
		t.Fatalf("after retention: %+v", got)
	}
}

// ---- feed ----

func TestLoadFeed_StartedAndFinishedEvents(t *testing.T) {
	h := twoNodes(t)
	id := h.report("m").SessionID
	var started *LoadStart
	for _, ev := range h.feedLog {
		if ev.Kind == FeedLoadStarted {
			started = ev.LoadStarted
		}
	}
	if started == nil || started.SessionID != id || started.Model != "m" || started.StartedAt == 0 ||
		len(started.Workers) != 0 {
		t.Fatalf("started event %+v", started)
	}
	h.healthy("m")
	var fin []*LoadOutcome
	for _, ev := range h.feedLog {
		if ev.Kind == FeedLoadFinished {
			fin = append(fin, ev.Outcome)
		}
	}
	if len(fin) != 1 || !reflect.DeepEqual(*fin[0], h.recent()[0]) {
		t.Fatalf("finished events %+v, recent %+v", fin, h.recent())
	}
}
