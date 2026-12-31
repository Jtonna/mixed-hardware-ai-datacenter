package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// A plan made stale by a changed measurement is never used: not to place
// on free nodes, not to start on a claim. The load waits for the new run,
// whose need holds the change (here a kill at 4000: 4400).

var killAt4000 = measure.Row{ID: measuredID, Kills: []measure.Kill{{Reason: "oom_kill", At: time.Unix(1, 0), Need: measure.Need{DeviceMiB: 4000}}}}

func TestMeasure_StalePlanDoesNotPlace(t *testing.T) {
	h, sv := measureHarnessView(t)
	h.holdScripts = true
	h.request("s")
	facts := sv.facts["a"]
	delete(sv.facts, "a") // no room on a yet: the entry waits with its plan
	h.step(h.runScript(h.heldScripts[0]))
	h.c.putMeasure(killAt4000)
	sv.facts["a"] = facts // room appears
	h.step(evTick{})
	if len(h.generics) != 0 {
		t.Fatalf("launched from the stale plan, expecting %d MiB", h.lastGeneric().Spec.ExpectMiB)
	}
	if runHeld(h, 1) != 1 {
		t.Fatal("no new run")
	}
	h.step(evTick{})
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4400 {
		t.Fatalf("expects %d MiB, want 4400", n)
	}
}

// The claim path: s claims a and evicts big; while big stops, the row s's
// plan read changes (the reviewer's case: an evicted profile of the same
// key writes its peak). s keeps the claim and starts from the new plan.
func TestMeasure_StalePlanDoesNotStartOnAClaim(t *testing.T) {
	h, _ := measureHarnessView(t)
	h.placed("big", 12000, onNodes("a"), func(p *core.Profile) { p.TTL = ptrDur(0) })
	h.cfg.Defaults.MinHold = 0
	h.release(h.ready("big"))
	h.generics = nil // from here on: s only
	h.holdScripts = true
	h.request("s")
	h.step(h.runScript(h.heldScripts[0]))
	e := h.c.entries["s"]
	if e == nil || !e.claimed() {
		t.Fatalf("s did not claim a: %+v", e)
	}
	h.c.putMeasure(killAt4000)
	h.settleAll()
	if len(h.generics) != 0 {
		t.Fatalf("started on the claim from the stale plan, expecting %d MiB", h.lastGeneric().Spec.ExpectMiB)
	}
	if e := h.c.entries["s"]; e == nil || !e.claimed() {
		t.Fatal("the claim was dropped while the new plan was made")
	}
	if runHeld(h, 1) != 1 {
		t.Fatal("no new run")
	}
	h.settleAll()
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4400 {
		t.Fatalf("expects %d MiB, want 4400", n)
	}
}

// A reducer failing with a huge message stores, logs and records at most
// measure.MaxTextBytes of it (review M2: 5 MB went everywhere).
func TestMeasure_ReduceErrorIsCut(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", strings.Replace(measuredScript, "    total = 0\n", "    fail(\"x\" * 5000000)\n    total = 0\n", 1))
	h.c.meas.persist = true
	g := loadMeasured(h, "x = 1")
	h.release(g)
	r := measuredRow(t, h, measuredID)
	if r.ReduceError == "" || len(r.ReduceError) > measure.MaxTextBytes {
		t.Fatalf("reduce_error is %d bytes", len(r.ReduceError))
	}
	for _, e := range h.histTypes(history.TLearnedNeed) {
		if len(e.Summary) > 2*measure.MaxTextBytes {
			t.Fatalf("a history summary of %d bytes", len(e.Summary))
		}
	}
	for _, l := range h.logs.all() {
		if n := len(fmt.Sprint(l.Attrs)); n > 4*measure.MaxTextBytes {
			t.Fatalf("a log line of %d bytes: %s", n, l.Msg)
		}
	}
}

// The reduced_end write (on_end at an instance's end) is a change like any
// other (review M1 on the post-ready lines): a waiting plan that read the
// row is stale and runs again before it places.
func TestMeasure_EndResultMakesAPlanStale(t *testing.T) {
	h, sv := measureHarnessView(t)
	h.holdScripts = true
	h.request("s")
	facts := sv.facts["a"]
	delete(sv.facts, "a")
	h.step(h.runScript(h.heldScripts[0]))
	h.step(evScriptReduced{profile: "s", id: measuredID, end: true, res: script.Reduced{JSON: []byte(`{"largest":1}`)}})
	sv.facts["a"] = facts
	h.step(evTick{})
	if len(h.generics) != 0 {
		t.Fatal("launched from a plan made before the end result")
	}
	// The new run was issued while node a was out of the view, so it can
	// name no node a; when a is back the script decides again (the
	// left-node wait, scriptLeftWait), and that run places.
	if runHeld(h, 1) < 1 {
		t.Fatal("no new run")
	}
	if len(h.generics) != 1 {
		t.Fatalf("%d launches after the new run, want 1", len(h.generics))
	}
}

// An on_end failing with a huge message stores and records at most
// measure.MaxTextBytes of it, as on_ready's (review M2 on reduced_end).
func TestMeasure_ReduceEndErrorIsCut(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", measuredScript+"\ndef on_end(lines, need, info):\n    fail(\"y\" * 5000000)\n")
	h.c.meas.persist = true
	g := loadMeasured(h, "x = 1")
	h.release(g)
	h.unloadNow("s")
	h.settleAll()
	r := measuredRow(t, h, measuredID)
	if r.ReduceEndError == "" || len(r.ReduceEndError) > measure.MaxTextBytes {
		t.Fatalf("reduce_end_error is %d bytes", len(r.ReduceEndError))
	}
	for _, e := range h.histTypes(history.TLearnedNeed) {
		if len(e.Summary) > 2*measure.MaxTextBytes {
			t.Fatalf("a history summary of %d bytes", len(e.Summary))
		}
	}
}
