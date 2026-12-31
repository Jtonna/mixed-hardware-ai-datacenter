package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Worker health for script profiles: the roles that do not serve are watched
// as any other worker (workerhealth.go), with the same states and effects.

const helperAddr = "192.0.2.3:50101"

// scriptPairLoading has "m-a" loading: its serving role on "a" and its helper,
// ready at helperAddr, on "d". The connect probe runs every 10 s.
func scriptPairLoading(t *testing.T) (*harness, *waiter) {
	t.Helper()
	h, _ := scriptHarness(t)
	h.cfg.Defaults.WorkerProbeInterval = 10 * time.Second
	h.scripted("m-a", hostAndWorker(3000, 2000, 500)).TTL = ptrDur(0)
	w := h.request("m-a")
	h.rolesUp(map[core.NodeID]string{"d": helperAddr})
	h.wantState("m-a", "starting")
	return h, w
}

// scriptPairIdle is scriptPairLoading, ready and with no request in flight.
func scriptPairIdle(t *testing.T) *harness {
	t.Helper()
	h, w := scriptPairLoading(t)
	h.healthy("m-a")
	h.release(h.granted(w))
	h.wantState("m-a", "ready")
	return h
}

// The helper's port stops answering while nothing else tells of the node: the
// outcome of a built-in load's worker in the same state (suspect, then hung
// after three times worker_silence, its node quarantined, nothing stopped).
func TestScriptWorkerHealth_SilentHelperIsSuspectThenHung(t *testing.T) {
	h := scriptPairIdle(t)
	h.view.stale() // the heartbeat is unknown from 60 s on
	h.wprober.setDown(helperAddr, true)
	h.advance(100 * time.Second)
	h.wantHealth("d", HealthSuspect)
	if h.logs.find("worker hung") != nil || h.c.quarantined("d") {
		t.Fatal("hung too early")
	}
	h.advance(25 * time.Second)
	got := h.wantHealth("d", HealthHung)
	if got.Channels.Probe != ChanSilent || got.Channels.Heartbeat != ChanUnknown || got.Channels.Upload != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	if recs := h.logs.find("worker hung", "node", "d"); len(recs) != 1 || recs[0].Level.String() != "ERROR" || recs[0].Attrs["instances"] != "m-a" {
		t.Fatalf("worker hung records %+v", recs)
	}
	if q := h.logs.find("node quarantined", "node", "d"); len(q) != 1 || !strings.Contains(fmt.Sprint(q[0].Attrs["err"]), errWorkerHung.Error()) {
		t.Fatalf("quarantine records %+v", q)
	}
	if !h.c.quarantined("d") || h.c.quarantined("a") {
		t.Fatal("the helper's node must be quarantined, the serving node not")
	}
	h.wantState("m-a", "ready") // hung does not stop anything

	h.wprober.setDown(helperAddr, false)
	h.view.fresh()
	h.advance(11 * time.Second)
	h.wantHealth("d", HealthOK)
	var states []string
	for _, e := range h.healthEvents() {
		if e.Node != "d" || e.Addr != helperAddr || e.Health == nil {
			t.Fatalf("event %+v", e)
		}
		states = append(states, e.Health.State)
	}
	if s := strings.Join(states, " "); s != "suspect hung ok" {
		t.Fatalf("workerHealth events %q", s)
	}
}

// The case a scheduler with agents meets: the node still reports, only the
// helper's port is silent. Suspect, however long it lasts: no quarantine, and
// the instance stays, as for a built-in load
// (TestWorkerHealth_ProbeAloneIsOnlySuspectWhileTheViewIsLive).
func TestScriptWorkerHealth_SilentHelperOnALiveNodeIsSuspect(t *testing.T) {
	h := scriptPairIdle(t)
	h.wprober.setDown(helperAddr, true)
	h.advance(10 * time.Minute)
	got := h.wantHealth("d", HealthSuspect)
	if got.Channels.Probe != ChanSilent || got.Channels.Heartbeat != ChanOK {
		t.Fatalf("channels %+v", got.Channels)
	}
	evs := h.healthEvents()
	if len(evs) != 1 || evs[0].Node != "d" || evs[0].Health == nil || evs[0].Health.State != HealthSuspect {
		t.Fatalf("workerHealth events %+v", evs)
	}
	if h.logs.find("worker hung") != nil || h.c.quarantined("d") {
		t.Fatal("a suspect helper's node was quarantined")
	}
	h.wantState("m-a", "ready")
}

// While the instance loads its helper may be receiving, so it is watched but
// not connected to; the same with a request in flight. The serving role is not
// a worker and is never probed.
func TestScriptWorkerHealth_ProbeOnlyWhenIdle(t *testing.T) {
	h, w := scriptPairLoading(t)
	h.advance(60 * time.Second)
	h.wantHealth("d", HealthOK)
	if n := h.wprober.callsTo(helperAddr); n != 0 {
		t.Fatalf("probed %d times while loading", n)
	}
	h.healthy("m-a")
	g := h.granted(w)
	h.advance(60 * time.Second)
	if n := h.wprober.callsTo(helperAddr); n != 0 {
		t.Fatalf("probed %d times with a request in flight", n)
	}
	h.release(g)
	h.advance(25 * time.Second)
	n := h.wprober.callsTo(helperAddr)
	if n < 2 {
		t.Fatalf("probed %d times while idle, want every 10 s", n)
	}
	if h.nodeHealth("a") != nil {
		t.Fatal("the serving role is watched as a worker")
	}
	h.step(evUnload{profile: "m-a", force: true})
	h.advance(60 * time.Second)
	if got := h.wprober.callsTo(helperAddr); got != n || h.nodeHealth("d") != nil {
		t.Fatalf("still watched after the unload: %d more probes, health %+v", got-n, h.nodeHealth("d"))
	}
}

// The helper of a loading instance is watched too: its node's silence is seen
// before the node counts as lost (30 s without agents).
func TestScriptWorkerHealth_SilentNodeOfALoadingHelper(t *testing.T) {
	h, _ := scriptPairLoading(t)
	h.c.agents = false // with agents a silent node is lost at once, before any health rule
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(7 * time.Second)
	h.wantHealth("d", HealthSuspect)
	h.advance(14 * time.Second)
	if got := h.wantHealth("d", HealthHung); got.Channels.Heartbeat != ChanSilent {
		t.Fatalf("channels %+v", got.Channels)
	}
	if !h.c.quarantined("d") || h.c.quarantined("a") {
		t.Fatal("the helper's node must be quarantined, the serving node not")
	}
	h.wantState("m-a", "starting")
}
