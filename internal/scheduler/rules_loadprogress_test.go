package scheduler

import (
	"math"
	"testing"
	"time"
)

// Load progress: what /api/status and /running show for an instance that is
// still loading: how long it has been. A script's load has no measured or
// estimated upload.

const mb = 1_000_000

func (h *harness) loadStatus(profile string) InstanceStatus {
	h.t.Helper()
	for _, in := range h.c.statusDoc().Instances {
		if in.Profile == profile {
			return in
		}
	}
	h.t.Fatalf("no status for %s", profile)
	return InstanceStatus{}
}

func near(t *testing.T, what string, got *float64, want, tol float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s is absent, want %v", what, want)
	}
	if math.Abs(*got-want) > tol {
		t.Fatalf("%s = %v, want %v +- %v", what, *got, want, tol)
	}
}

func TestLoadProgress_ElapsedOnlyWhileLoading(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 8000)
	h.request("m")
	h.advance(50 * time.Second)
	s := h.loadStatus("m")
	near(t, "load_elapsed_s", s.LoadElapsedS, 50, 0.5)
	if s.LoadBytesTotal != nil || s.LoadBytesSent != nil || s.LoadProgress != nil || s.LoadEtaS != nil || s.LoadProgressSource != nil {
		t.Fatalf("a load with no known upload shows upload fields: %+v", s)
	}
	got := h.c.runningList()
	if len(got) != 1 || got[0].Profile != "m" || got[0].State != RunningStarting || got[0].LoadProgress != nil {
		t.Fatalf("running %+v", got)
	}
	in := h.inst("m")
	h.healthy("m")
	h.step(evLoadSample{iid: in.iid, bytes: 5, sockets: 1}) // late result
	s = h.loadStatus("m")
	if s.LoadElapsedS != nil || s.LoadProgress != nil || s.LoadBytesTotal != nil {
		t.Fatalf("a ready instance shows load fields: %+v", s)
	}
}

func TestLoadProgress_LoggedEvery30SecondsUntilReady(t *testing.T) {
	h := fleetHarness(t).nodes(ps5("a", 2, 15000))
	h.placed("m", 8000)
	h.request("m")
	h.advance(29 * time.Second)
	if n := len(h.logs.find("load progress")); n != 0 {
		t.Fatalf("%d lines before 30 s", n)
	}
	h.advance(2 * time.Second)
	r := h.mustLog("load progress", "profile", "m")
	h.mustHaveAttrs(r, "elapsed")
	if r.Level.String() != "INFO" {
		t.Fatalf("level %v", r.Level)
	}
	h.advance(60 * time.Second)
	if n := len(h.logs.find("load progress", "profile", "m")); n != 3 {
		t.Fatalf("%d lines after 91 s, want 3", n)
	}
	h.healthy("m")
	h.advance(120 * time.Second)
	if n := len(h.logs.find("load progress", "profile", "m")); n != 3 {
		t.Fatalf("logging went on after ready: %d lines", n)
	}
}

func TestLoadProgress_LocalOnlyPlacementHasNoUpload(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("m", 4000)
	h.request("m")
	h.wantState("m", "starting")
	h.advance(12 * time.Second)
	s := h.loadStatus("m")
	near(t, "load_elapsed_s", s.LoadElapsedS, 12, 0.5)
	if s.LoadBytesTotal != nil || s.LoadBytesSent != nil || s.LoadProgress != nil || s.LoadEtaS != nil || s.LoadProgressSource != nil {
		t.Fatalf("local-only load shows upload fields: %+v", s)
	}
	if got := h.c.runningList(); len(got) != 1 || got[0].LoadProgress != nil {
		t.Fatalf("running %+v", got)
	}
}

func TestLoadProgress_LoggedForLocalLoadsToo(t *testing.T) {
	h := fleetHarness(t).nodes(hostNode(7000))
	h.command("m", 4000)
	h.request("m")
	h.advance(31 * time.Second)
	r := h.mustLog("load progress", "profile", "m")
	h.mustHaveAttrs(r, "elapsed")
	if _, ok := r.Attrs["percent"]; ok {
		t.Fatalf("local-only line has a percent: %v", r.Attrs)
	}
}
