package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
)

// The end reduction (on_end, measure.go scriptEndReduce): the lines the
// serving role logs after ready, reduced when the instance ends.

// endScript keeps the largest "ckpt = N" logged after ready, never lower
// than the stored one (prior: the script's policy), warns above
// reduce_args' cell by more than 1 %, and the next plan asks for 100 MiB
// plus twice that much RAM.
const endScript = `
def on_ready(lines, need):
    return {"lines": len(lines)}

def on_end(lines, need, info):
    prior, args = info["prior"], info["args"]
    largest = prior["reduced_end"].get("largest", 0)
    for l in lines:
        if l.startswith("ckpt ="):
            if l == "ckpt = boom":
                fail("boom")
            largest = max(largest, int(l.split("=")[1].strip()))
    out = {"largest": largest, "seen_ready": prior["reduced"].get("lines", -1)}
    if largest * 100 > args["cell"] * 101:
        out["warnings"] = ["checkpoint %d MiB, the formula says %d" % (largest, args["cell"])]
    return out

def plan(req, fleet):
    e = engine("fake")
    m = fleet.measured("end-k", "a", e)
    r = role("a", e, program = "serve", args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 4000, ram_mib = 100 + 2 * m.get("reduced_end", {}).get("largest", 0)), name = "serve")
    return plan([r], api = "chat", log_match = ["^ckpt =", "^x ="], measure_key = "end-k", reduce_args = {"cell": 50})
`

var endID = measure.ID{Key: "end-k", Node: "a", Engine: "fake", Digest: "files:d1"}

func endHarness(t *testing.T) *harness {
	h, _ := scriptHarness(t)
	h.scripted("e", endScript)
	h.c.meas.persist = true
	return h
}

// loadEnd loads "e" with one load line, makes it ready and feeds after.
func loadEnd(h *harness, after ...string) *grant {
	h.t.Helper()
	w := h.request("e")
	f := h.lastGeneric().LogFilter
	f.Feed("x = 1")
	h.healthy("e")
	for _, l := range after {
		f.Feed(l)
	}
	return h.granted(w)
}

func warnedWith(h *harness, text string) bool {
	for _, e := range h.histTypes(history.TLearnedNeed) {
		if strings.Contains(e.Summary, text) {
			return true
		}
	}
	return false
}

// The lines logged after ready reach on_end at the instance's end, with
// the ready result and the last end result as prior and reduce_args as
// args; a smaller later figure does not lower the stored one; the next
// plan reads it; the warning is an event.
func TestMeasure_EndReduceSeesTheLinesAfterReady(t *testing.T) {
	h := endHarness(t)
	h.release(loadEnd(h, "ckpt = 40", "noise", "ckpt = 60", "ckpt = 45"))
	unloadSettledE(h)
	r := measuredRow(t, h, endID)
	if string(r.ReducedEnd) != `{"largest":60,"seen_ready":1,"warnings":["checkpoint 60 MiB, the formula says 50"]}` || r.EndLines != 3 || r.ReducedEndAt.IsZero() {
		t.Fatalf("end %s lines %d", r.ReducedEnd, r.EndLines)
	}
	if !warnedWith(h, "checkpoint 60 MiB, the formula says 50") {
		t.Fatal("no warning event")
	}
	h.release(loadEnd(h, "ckpt = 30"))
	if n := h.lastGeneric().Spec.ExpectRAMMiB; n != 220 {
		t.Fatalf("the next load expects %d MiB of RAM, want 100 + 2 x 60", n)
	}
	unloadSettledE(h)
	if r := measuredRow(t, h, endID); !strings.Contains(string(r.ReducedEnd), `"largest":60`) {
		t.Fatalf("lowered: %s", r.ReducedEnd)
	}
}

// The end reduce never holds up the unload: the node is free while it is
// still to run; a failure keeps the last result; a kill runs it too.
func TestMeasure_EndReduceOffTheUnloadPath(t *testing.T) {
	h := endHarness(t)
	h.release(loadEnd(h, "ckpt = 60"))
	h.holdReduces = true
	unloadSettledE(h)
	if h.c.insts["e"] != nil || !h.c.isFree("a") || len(h.heldReduces) != 1 || !h.heldReduces[0].end {
		t.Fatalf("instance %v, node free %v, held %d", h.c.insts["e"], h.c.isFree("a"), len(h.heldReduces))
	}
	if len(measuredRow(t, h, endID).ReducedEnd) != 0 {
		t.Fatal("written before the reduce ran")
	}
	h.step(h.runReduce(h.heldReduces[0]))
	h.holdReduces, h.heldReduces = false, nil
	before := measuredRow(t, h, endID)
	if !strings.Contains(string(before.ReducedEnd), `"largest":60`) {
		t.Fatalf("end %s", before.ReducedEnd)
	}
	h.release(loadEnd(h, "ckpt = boom"))
	unloadSettledE(h)
	r := measuredRow(t, h, endID)
	if string(r.ReducedEnd) != string(before.ReducedEnd) || !strings.Contains(r.ReduceEndError, "boom") {
		t.Fatalf("end %s err %q", r.ReducedEnd, r.ReduceEndError)
	}
	g := loadEnd(h, "ckpt = 90")
	in := h.inst("e")
	h.release(g)
	h.exitChild(in.iid, instance.ExitStatus{Code: -1, Signal: "KILL", Reason: string(agentproto.ExitOOMKill) + ": killed"})
	h.step(evViewChanged{})
	r = measuredRow(t, h, endID)
	if !strings.Contains(string(r.ReducedEnd), `"largest":90`) || r.ReduceEndError != "" || len(r.Kills) != 1 {
		t.Fatalf("after the kill: end %s err %q kills %d", r.ReducedEnd, r.ReduceEndError, len(r.Kills))
	}
}

// With an instance end in the cycle: plan, load, ready write, serve, end
// writes, then quiet; the next load plans once, with the new figure, and
// nothing re-plans a serving instance.
func TestMeasure_NoLoopThroughAnInstanceEnd(t *testing.T) {
	h := endHarness(t)
	h.holdScripts = true
	for cycle := 1; cycle <= 2; cycle++ {
		w := h.request("e")
		if runHeld(h, cycle-1) != 1 {
			t.Fatalf("cycle %d: no plan", cycle)
		}
		f := h.lastGeneric().LogFilter
		f.Feed("x = 1")
		h.healthy("e")
		g := h.granted(w)
		f.Feed(fmt.Sprintf("ckpt = %d", 40+cycle*10))
		h.c.takeNeedOps()
		h.advance(10 * time.Minute)
		if len(h.heldScripts) != cycle || len(measureOps(h)) != 0 {
			t.Fatalf("cycle %d serving: runs %d", cycle, len(h.heldScripts))
		}
		h.release(g)
		unloadSettledE(h)
		ops := measureOps(h)
		if len(ops) == 0 || !strings.Contains(string(ops[len(ops)-1].ReducedEnd), fmt.Sprintf(`"largest":%d`, 40+cycle*10)) {
			t.Fatalf("cycle %d end writes %+v", cycle, ops)
		}
		h.advance(10 * time.Minute)
		if len(h.heldScripts) != cycle || len(measureOps(h)) != 0 {
			t.Fatalf("cycle %d after the end: runs %d: a loop", cycle, len(h.heldScripts))
		}
	}
	if n := h.lastGeneric().Spec.ExpectRAMMiB; n != 200 {
		t.Fatalf("second load RAM %d, want 100 + 2 x 50", n)
	}
}

// A plan without on_end keeps nothing after ready (the filter stops at
// Take), and on_end without log_match is refused.
func TestMeasure_NoEndReduceWithoutOnEnd(t *testing.T) {
	h := measureHarness(t)
	h.holdReduces = true
	w := h.request("s")
	f := h.lastGeneric().LogFilter
	h.healthy("s")
	f.Feed("x = 5")
	if l, _ := f.TakeAfter(); len(l) != 0 {
		t.Fatalf("kept after ready: %v", l)
	}
	n := len(h.heldReduces)
	h.release(h.granted(w))
	unloadSettled(h)
	if len(h.heldReduces) != n {
		t.Fatal("an end reduce without on_end")
	}
}

func unloadSettledE(h *harness) {
	h.t.Helper()
	h.unloadNow("e")
	h.advance(time.Minute)
	h.viewChanged()
}

// Review S2 (second round), the bad order: the instance ends, a request for
// the profile comes before its on_end has landed. The load waits for it and
// is planned with what it learned (100 + 2 x 60 MiB of RAM), not before it
// with the figure of before (100).
func TestMeasure_NextLoadWaitsForThePendingEnd(t *testing.T) {
	h := endHarness(t)
	h.release(loadEnd(h, "ckpt = 60"))
	h.holdReduces = true
	unloadSettledE(h)
	if len(h.heldReduces) != 1 || !h.heldReduces[0].end {
		t.Fatalf("held %d", len(h.heldReduces))
	}
	launched := len(h.generics)
	w := h.request("e")
	h.step(evTick{})
	if len(h.generics) != launched {
		t.Fatalf("launched before the last on_end landed, expecting %d MiB of RAM", h.lastGeneric().Spec.ExpectRAMMiB)
	}
	if why := h.c.entries["e"]; why == nil {
		t.Fatal("the request was dropped")
	}
	h.step(h.runReduce(h.heldReduces[0]))
	h.holdReduces, h.heldReduces = false, nil
	h.step(evTick{})
	if len(h.generics) != launched+1 {
		t.Fatalf("%d launches after the on_end landed, want 1", len(h.generics)-launched)
	}
	if n := h.lastGeneric().Spec.ExpectRAMMiB; n != 220 {
		t.Fatalf("the next load expects %d MiB of RAM, want 100 + 2 x 60", n)
	}
	h.healthy("e")
	h.release(h.granted(w))
	if len(h.c.meas.endPending) != 0 {
		t.Fatalf("pending left: %v", h.c.meas.endPending)
	}
}
