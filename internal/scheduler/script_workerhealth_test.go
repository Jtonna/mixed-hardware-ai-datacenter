package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// silentBeforeLost keeps a silent node from counting as lost for a while, so
// its health rules can show.
const silentBeforeLost = 30 * time.Second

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
	if got.Channels.Probe != ChanSilent || got.Channels.Heartbeat != ChanUnknown {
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
// before the node counts as lost (here 30 s; in service a lost node is at once).
func TestScriptWorkerHealth_SilentNodeOfALoadingHelper(t *testing.T) {
	h, _ := scriptPairLoading(t)
	h.c.agentLossAfter = silentBeforeLost // silent for a while before it counts as lost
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

// With worker_probe_during_inference on, a request in flight does not stop
// the probe.
func TestScriptWorkerHealth_ProbeRunsWithARequestInFlightWhenSwitchedOn(t *testing.T) {
	h, w := scriptPairLoading(t)
	h.cfg.Defaults.WorkerProbeDuringInference = true
	h.healthy("m-a")
	g := h.granted(w) // not released: a request is in flight
	n := h.wprober.callsTo(helperAddr)
	h.advance(35 * time.Second)
	if got := h.wprober.callsTo(helperAddr); got-n < 3 {
		t.Fatalf("probed %d times in 35 s with the switch on, want every 10 s", got-n)
	}
	h.release(g)
}

func TestScriptWorkerHealth_ProbeResumesWhenTheRequestEnds(t *testing.T) {
	h, w := scriptPairLoading(t)
	h.healthy("m-a")
	g := h.granted(w)
	h.advance(60 * time.Second)
	if ch := h.wantHealth("d", HealthOK).Channels.Probe; ch != ChanUnknown {
		t.Fatalf("probe channel %s, want unknown while a request runs", ch)
	}
	h.release(g)
	h.advance(time.Second)
	if h.wprober.callsTo(helperAddr) == 0 {
		t.Fatal("no probe after the request ended")
	}
	h.wantHealth("d", HealthOK)
}

func TestScriptWorkerHealth_TwoFailedProbesAreNotSilent(t *testing.T) {
	h := scriptPairIdle(t)
	h.wprober.setDown(helperAddr, true)
	h.advance(15 * time.Second) // at most two failures
	if got := h.nodeHealth("d"); got.Channels.Probe == ChanSilent {
		t.Fatalf("probe silent after fewer than 3 failures: %+v", got)
	}
	h.wprober.setDown(helperAddr, false)
	h.advance(60 * time.Second)
	h.wantHealth("d", HealthOK)
}

// The node stops reporting and the helper's port stops answering, the model
// loaded and idle: hung as soon as the second channel is silent.
func TestScriptWorkerHealth_HeartbeatAndProbeSilentIsHung(t *testing.T) {
	h := scriptPairIdle(t)
	h.c.agentLossAfter = silentBeforeLost // silent for a while before it counts as lost
	h.wprober.setDown(helperAddr, true)
	h.advance(10 * time.Second)
	h.view.modify("d", func(n *core.Node) { n.Online = false }) // heartbeat silent 30 s later
	h.viewChanged()
	h.cfg.Defaults.WorkerSilence = 28 * time.Second // below node loss (30 s)
	h.advance(27 * time.Second)
	h.wantHealth("d", HealthSuspect)
	if h.logs.find("worker hung") != nil {
		t.Fatal("hung before the second channel was silent")
	}
	h.advance(2 * time.Second)
	recs := h.logs.find("worker hung")
	if len(recs) != 1 || recs[0].Level.String() != "ERROR" {
		t.Fatalf("worker hung records: %+v", recs)
	}
	r := recs[0].Attrs
	if r["node"] != core.NodeID("d") || r["addr"] != nil || r["instances"] != "m-a" ||
		!strings.Contains(r["silent"].(string), "heartbeat=") || !strings.Contains(r["silent"].(string), "probe=") {
		t.Fatalf("attrs %v", r)
	}
	if !h.c.quarantined("d") || h.c.quarantined("a") || len(h.logs.find("node quarantined", "node", "d")) != 1 {
		t.Fatal("the helper's node must be quarantined once, the serving node not")
	}
	h.advance(5 * time.Minute)
	if n := len(h.logs.find("worker hung")); n != 1 {
		t.Fatalf("worker hung logged %d times", n)
	}
}

func TestScriptWorkerHealth_StaleViewDoesNotMakeTheHeartbeatSilent(t *testing.T) {
	h := scriptPairIdle(t)
	h.view.stale()
	h.advance(61 * time.Second) // the view is stale now
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(5 * time.Minute)
	got := h.wantHealth("d", HealthOK)
	if _, silent := got.SilentForS["heartbeat"]; silent || got.Channels.Heartbeat != ChanUnknown {
		t.Fatalf("d = %+v, want heartbeat unknown", got)
	}
}

func TestScriptWorkerHealth_RecoveryNeedsEveryKnownChannelHealthy(t *testing.T) {
	h := scriptPairIdle(t)
	h.view.stale()
	h.wprober.setDown(helperAddr, true)
	h.advance(130 * time.Second)
	h.wantHealth("d", HealthHung)

	h.view.fresh() // the heartbeat is known and ok again, the probe is still silent
	h.advance(time.Second)
	h.wantHealth("d", HealthHung)
	if len(h.logs.find("worker recovered")) != 0 {
		t.Fatal("recovered while the probe is silent")
	}
	h.wprober.setDown(helperAddr, false)
	h.advance(10 * time.Second)
	got := h.wantHealth("d", HealthOK)
	if got.Channels.Probe != ChanOK || got.Channels.Heartbeat != ChanOK || len(got.SilentForS) != 0 {
		t.Fatalf("after recovery %+v", got)
	}
	recs := h.logs.find("worker recovered", "node", "d")
	if len(recs) != 1 || recs[0].Level.String() != "INFO" || recs[0].Attrs["hung_for"] == nil {
		t.Fatalf("recovered records %+v", recs)
	}
}

// The default: the connect probe never runs and its channel is unknown, while
// the heartbeat still counts.
func TestScriptWorkerHealth_ProbeOffOtherChannelsStayOn(t *testing.T) {
	h, w := scriptPairLoading(t)
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.healthy("m-a")
	h.release(h.granted(w))
	h.wprober.setDown(helperAddr, true)
	h.advance(10 * time.Minute)
	if n := h.wprober.callsTo(helperAddr); n != 0 {
		t.Fatalf("probed %d times with the probe off", n)
	}
	got := h.wantHealth("d", HealthOK)
	if got.Channels.Probe != ChanUnknown || got.Channels.Heartbeat != ChanOK {
		t.Fatalf("channels %+v, want probe unknown and heartbeat ok", got.Channels)
	}
}

// With the probe off, an idle loaded model whose helper's node stops
// reporting: suspect from the heartbeat alone, hung after 3 x worker_silence.
func TestScriptWorkerHealth_HeartbeatAloneIsSuspectThenHungWithProbeOff(t *testing.T) {
	h := scriptPairIdle(t)
	h.c.agentLossAfter = silentBeforeLost // silent for a while before it counts as lost
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(4 * time.Second)
	h.wantHealth("d", HealthOK)
	h.advance(2 * time.Second)
	if got := h.wantHealth("d", HealthSuspect); got.Channels.Heartbeat != ChanSilent || got.Channels.Probe != ChanUnknown {
		t.Fatalf("channels %+v", got.Channels)
	}
	h.advance(12 * time.Second) // below 3 x 5 s of silence
	h.wantHealth("d", HealthSuspect)
	if h.logs.find("worker hung") != nil || h.c.quarantined("d") {
		t.Fatal("hung before 3 x worker_silence")
	}
	h.advance(3 * time.Second)
	h.wantHealth("d", HealthHung)
	if len(h.logs.find("worker hung")) != 1 || !h.c.quarantined("d") || h.c.quarantined("a") {
		t.Fatal("not logged once and quarantined (the helper's node only)")
	}
}

// The heartbeat-alone rule needs no channel known ok: while the probe answers,
// a silent heartbeat stays suspect.
func TestScriptWorkerHealth_HeartbeatAloneStaysSuspectWhileTheProbeIsOk(t *testing.T) {
	h := scriptPairIdle(t)
	h.c.agentLossAfter = silentBeforeLost // silent for a while before it counts as lost
	h.cfg.Defaults.WorkerSilence = 5 * time.Second
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(25 * time.Second) // above 3 x 5 s, before node loss
	if got := h.wantHealth("d", HealthSuspect); got.Channels.Probe != ChanOK {
		t.Fatalf("channels %+v", got.Channels)
	}
}

// The core never connects itself: it emits an effect and takes the result as
// an event. With the probes held, nothing is decided.
func TestScriptWorkerHealth_ProbeResultIsAnEventNotAnInlineCall(t *testing.T) {
	h := scriptPairIdle(t)
	h.advance(time.Second)
	h.wprobes = nil
	h.holdWorkerProbes = true
	h.wprober.setDown(helperAddr, true)
	h.advance(60 * time.Second)
	if n := len(h.wprobes); n != 1 {
		t.Fatalf("%d probes emitted while the first is pending, want 1", n)
	}
	h.wantHealth("d", HealthOK)
}
