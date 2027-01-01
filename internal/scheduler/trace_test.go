package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Transaction ids (observability plan, section e): a load names the requests
// it was started for, and every event of the instance carries its key.

func TestTrace_LoadNamesItsCauseAndCarriesTheInstanceKey(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	w1 := &waiter{profile: "m", reply: make(chan answer, 2), reqID: 1796918533000001}
	w2 := &waiter{profile: "m", reply: make(chan answer, 2), reqID: 1796918533000002}
	h.step(evAcquire{w: w1})
	h.step(evAcquire{w: w2})
	h.wantState("m", "starting")
	in := h.c.insts["m"]
	if want := instanceKey(in.entryCreated, in.entrySeq); in.key != want || !strings.HasPrefix(in.key, "in-") {
		t.Fatalf("instance key %q", in.key)
	}
	h.advance(1)
	h.healthy("m")
	st := h.of(history.TLoadStarted)
	if len(st) != 1 || st[0].Data["cause_request_id"] != int64(1796918533000001) || st[0].InstanceKey != in.key {
		t.Fatalf("loadStarted %+v", st)
	}
	if ids, _ := st[0].Data["request_ids"].([]int64); len(ids) < 1 || ids[0] != 1796918533000001 {
		t.Fatalf("request_ids %v", st[0].Data["request_ids"])
	}
	pc := h.of(history.TPlacementChosen)
	if len(pc) != 1 || pc[0].InstanceKey != in.key || pc[0].Data["cause_request_id"] != int64(1796918533000001) || pc[0].Data["need_mib"] == nil {
		t.Fatalf("placementChosen %+v", pc)
	}
	for _, e := range h.of(history.TLoadFinished) {
		if e.InstanceKey != in.key {
			t.Fatalf("loadFinished without the key: %+v", e)
		}
	}
	a := <-w1.reply
	if a.grant == nil || a.grant.InstanceKey != in.key {
		t.Fatalf("grant %+v", a.grant)
	}
}

func TestTrace_LoadWithoutRequestHasNoCause(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.request("m")
	h.advance(1)
	h.healthy("m")
	for _, e := range h.of(history.TLoadStarted) {
		if _, ok := e.Data["cause_request_id"]; ok {
			t.Fatalf("a load with no request id names a cause: %+v", e)
		}
	}
}

func TestTrace_RequestIDOnContext(t *testing.T) {
	if RequestIDFrom(context.Background()) != 0 || RequestIDFrom(WithRequestID(context.Background(), 0)) != 0 {
		t.Fatal("no id must read 0")
	}
	if RequestIDFrom(WithRequestID(context.Background(), 42)) != 42 {
		t.Fatal("id lost")
	}
}

// A session-less event about a profile is not given the key of the
// profile's current instance (a projection, a refusal); only keyLast keys
// one, for an event about that instance.
func TestTrace_SessionlessEventIsKeylessUnlessKeyed(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.request("m")
	in := h.c.insts["m"]
	if in == nil {
		t.Fatal("no instance")
	}
	h.c.record("requestRefused", "warn", "m", "x", nil, "", nil)
	if got := h.c.hist[len(h.c.hist)-1].InstanceKey; got != "" {
		t.Fatalf("a session-less event got key %q", got)
	}
	h.c.record("workerLaunchFailed", "warn", "m", "x", nil, "", nil)
	h.c.keyLast(in)
	if got := h.c.hist[len(h.c.hist)-1].InstanceKey; got != in.key {
		t.Fatalf("keyLast = %q, want %q", got, in.key)
	}
	h.c.record("x", "info", "m", "x", nil, "ld-unknown", nil)
	if got := h.c.hist[len(h.c.hist)-1].InstanceKey; got != "" {
		t.Fatalf("an unknown session must not get a key, got %q", got)
	}
}

// The key is made with the queue entry: the queue, the instance, the launch,
// the grant and every line of the load have it, also when the load went back
// to the queue and was tried again.
func TestTrace_KeyIsTheSameThroughTheQueueAReturnAndASecondTry(t *testing.T) {
	h := agentsPair(t)
	h.holdScripts = true
	w := h.request("m")
	e := h.entry("m")
	key := e.key
	if key != instanceKey(e.created, e.seq) || !strings.HasPrefix(key, "in-") {
		t.Fatalf("entry key %q", key)
	}
	if h.heldScripts[0].trace != key {
		t.Fatalf("the script's run has key %q, want %q", h.heldScripts[0].trace, key)
	}
	h.holdScripts = false
	h.step(h.runScript(h.heldScripts[0]))
	first := h.inst("m")
	if first.key != key || h.lastLaunch().spec.InstanceKey != key {
		t.Fatalf("instance %q, launch %q, want %q", first.key, h.lastLaunch().spec.InstanceKey, key)
	}
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonModelSourceUnreachable, Message: "share probe failed"})
	if got := h.entry("m").key; got != key {
		t.Fatalf("back in the queue with key %q, want %q", got, key)
	}
	h.advance(6 * time.Second)
	second := h.inst("m")
	if second.iid == first.iid || second.key != key || h.lastLaunch().spec.InstanceKey != key {
		t.Fatalf("second try: iid %d after %d, key %q, launch %q, want %q", second.iid, first.iid, second.key, h.lastLaunch().spec.InstanceKey, key)
	}
	h.launched(readyIDs())
	if g := h.lastGeneric(); g.InstanceKey != key {
		t.Fatalf("serving launch %q, want %q", g.InstanceKey, key)
	}
	h.healthy("m")
	g := h.granted(w)
	if g.InstanceKey != key {
		t.Fatalf("grant %q, want %q", g.InstanceKey, key)
	}
	lines := 0
	for _, r := range h.logs.all() {
		if r.Attrs["profile"] != "m" {
			continue
		}
		lines++
		if r.Attrs["instance_key"] != key {
			t.Errorf("line %q has key %v, want %q", r.Msg, r.Attrs["instance_key"], key)
		}
	}
	if lines < 8 {
		t.Errorf("only %d lines name the profile", lines)
	}

	// The next load is another one, with another key.
	h.release(g)
	if err := h.c.unload("m", false); err != nil {
		t.Fatal(err)
	}
	h.holdScripts = true
	h.request("m")
	if got := h.entry("m").key; got == key {
		t.Fatalf("a new load has the old key %q", got)
	}
}

// A probe's lines carry the key of the queue entry whose script asked for it.
func TestTrace_ProbeHelperLinesHaveTheAskersKey(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.step(evHelperWanted{key: "k", scope: "s", profile: "p", trace: "in-1-2", nodes: []core.NodeID{"gone"},
		req: script.ProbeRequest{Tool: "meta", Engine: "toy", Build: "b1", Helpers: helperReq("gone").Helpers}})
	h.mustLog("probe with helpers not started", "profile", "p", "instance_key", "in-1-2")
}
