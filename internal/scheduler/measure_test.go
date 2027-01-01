package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Script measurements (measure.go): rows at ready, the reducer over the
// filtered log, kills, peaks, stale plans and a restart.

func (h *harness) runReduce(ef effScriptReduce) event {
	host := runHost{nodes: ef.nodes, shared: testScriptHost, measures: ef.measures}
	if ef.end {
		res, err := script.ReduceEnd(context.Background(), ef.src, ef.req, host, script.Limits{}, ef.lines, ef.need, ef.info)
		return ef.reduced(res, err, 0)
	}
	res, err := script.Reduce(context.Background(), ef.src, ef.req, host, script.Limits{}, ef.lines, ef.need, ef.info)
	return ef.reduced(res, err, 0)
}

// measuredScript serves on node "a"; its device need is the larger of 4000
// and what learned() makes of the row, the library's policy written out:
// the logged total, the peak, and after a kill the need then plus a tenth
// (at least 256 MiB). on_ready sums the "x = N" lines it is given.
const measuredScript = `
def on_ready(lines, need):
    total = 0
    for l in lines:
        total += int(l.split("=")[1].strip())
    out = {"total_mib": total}
    if total > need.device_mib:
        out["warnings"] = ["logged %d MiB, stated %d" % (total, need.device_mib)]
    return out

def learned(stated, m):
    n = max(stated, m.get("peak_mib", 0), m.get("reduced", {}).get("total_mib", 0))
    for k in m.get("kills", []):
        n = max(n, k["device_mib"] + max(k["device_mib"] // 10, 256))
    return n

def plan(req, fleet):
    e = engine("fake")
    m = fleet.measured("fake-k", "a", e)
    r = role("a", e, program = "serve", args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = learned(4000, m), ram_mib = 500), name = "serve")
    return plan([r], api = "chat", log_match = ["^x ="], measure_key = "fake-k")
`

var measuredID = measure.ID{Key: "fake-k", Node: "a", Engine: "fake", Digest: "files:d1"}

func measureHarness(t *testing.T) *harness {
	h, _ := measureHarnessView(t)
	return h
}

func measureHarnessView(t *testing.T) (*harness, *scriptView) {
	h, sv := scriptHarness(t)
	h.scripted("s", measuredScript)
	h.c.meas.persist = true
	return h, sv
}

// unloadSettled unloads "s" and lets its node settle.
func unloadSettled(h *harness) {
	h.t.Helper()
	h.unloadNow("s")
	h.advance(time.Minute)
	h.viewChanged()
}

// loadMeasured loads "s", feeds lines to its log filter, makes it ready and
// returns its grant.
func loadMeasured(h *harness, lines ...string) *grant {
	h.t.Helper()
	w := h.request("s")
	f := h.lastGeneric().LogFilter
	if f == nil {
		h.t.Fatalf("no log filter on the generic launch")
	}
	for _, l := range lines {
		f.Feed(l)
	}
	h.healthy("s")
	return h.granted(w)
}

func measuredRow(t *testing.T, h *harness, id measure.ID) measure.Row {
	t.Helper()
	e, ok := h.c.meas.rows[id]
	if !ok {
		t.Fatalf("no row %s; have %v", id, h.c.meas.rows)
	}
	return e.row
}

func measureOps(h *harness) []measure.Row {
	var out []measure.Row
	for _, op := range h.c.takeNeedOps() {
		if op.measure != nil {
			out = append(out, *op.measure)
		}
	}
	return out
}

func TestMeasure_ReadyAndReducer(t *testing.T) {
	h := measureHarness(t)
	g := loadMeasured(h, "x = 3000", "noise that does not match", "x = 1500")
	r := measuredRow(t, h, measuredID)
	if r.Loads != 1 || r.Need != (measure.Need{DeviceMiB: 4000, RAMMiB: 500}) || r.Profile != "s" || r.Role != "serve" || !r.Serves || r.ReadyAt.IsZero() {
		t.Fatalf("%+v", r)
	}
	if string(r.Reduced) != `{"total_mib":4500,"warnings":["logged 4500 MiB, stated 4000"]}` || r.Lines != 2 || r.ReduceError != "" {
		t.Fatalf("reduced %s lines %d err %q", r.Reduced, r.Lines, r.ReduceError)
	}
	if ops := measureOps(h); len(ops) != 2 || string(ops[1].Reduced) != string(r.Reduced) {
		t.Fatalf("queued %+v", ops)
	}
	var warned bool
	for _, e := range h.histTypes(history.TLearnedNeed) {
		warned = warned || strings.Contains(e.Summary, "logged 4500 MiB, stated 4000")
	}
	if !warned {
		t.Fatalf("no warning in history %+v", h.histLog)
	}
	// The next plan uses the logged figure (the library's max()).
	h.release(g)
	unloadSettled(h)
	h.request("s")
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4500 {
		t.Fatalf("second load expects %d MiB, want 4500", n)
	}
}

// A failed reducer keeps the last result and records the error; the
// instance is ready all the same.
func TestMeasure_ReducerFailureKeepsTheLastResult(t *testing.T) {
	h := measureHarness(t)
	h.release(loadMeasured(h, "x = 100"))
	unloadSettled(h)
	before := measuredRow(t, h, measuredID)
	g := loadMeasured(h, "x = not a number")
	h.wantState("s", "ready")
	r := measuredRow(t, h, measuredID)
	if string(r.Reduced) != string(before.Reduced) || !strings.Contains(r.ReduceError, "script: ") || !r.ReducedAt.Equal(before.ReducedAt) {
		t.Fatalf("reduced %s err %q", r.Reduced, r.ReduceError)
	}
	h.release(g)
}

// A load whose program ends before it is ready fails the same way whatever
// the agent's reason: one 502, the wait before the next try, no retry. Only
// a memory kill is kept in the role's record.
func TestMeasure_KillBeforeReady(t *testing.T) {
	for reason, kills := range map[string]int{agentproto.ExitOOMKill: 1, agentproto.ExitStartFailed: 0} {
		h := measureHarness(t)
		w := h.request("s")
		h.exitChild(h.inst("s").iid, instance.ExitStatus{Code: 137, Signal: "KILL", Reason: reason})
		h.step(evViewChanged{})
		h.noInst("s")
		if e := h.failed(w, 502, ReasonLoadFailed); !strings.Contains(e.Error(), reason) {
			t.Errorf("%s: %v", reason, e)
		}
		if b, on := h.c.backoffActive("s"); !on || !b.until.Equal(h.c.now.Add(backoffBase)) {
			t.Errorf("%s: backoff %+v", reason, b)
		}
		n := 0
		for _, e := range h.c.meas.rows {
			n += len(e.row.Kills)
		}
		if n != kills {
			t.Errorf("%s: %d kills recorded, want %d", reason, n, kills)
		}
	}
}

// A memory kill of the role is recorded with the need at the time; the
// next plan asks for a tenth more (the script's policy, not the core's).
func TestMeasure_KillRecordedAndReadBack(t *testing.T) {
	h := measureHarness(t)
	g := loadMeasured(h, "x = 10")
	in := h.inst("s")
	h.release(g)
	h.exitChild(in.iid, instance.ExitStatus{Code: -1, Signal: "KILL", Reason: string(agentproto.ExitOOMKill) + ": killed"})
	h.step(evViewChanged{})
	h.noInst("s")
	r := measuredRow(t, h, measuredID)
	if len(r.Kills) != 1 || r.Kills[0].Reason != agentproto.ExitOOMKill || r.Kills[0].Need.DeviceMiB != 4000 {
		t.Fatalf("kills %+v", r.Kills)
	}
	h.advance(time.Hour) // past the backoff
	h.request("s")
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4400 {
		t.Fatalf("after the kill the plan expects %d MiB, want 4400", n)
	}
}

// A crash is not a memory kill: nothing is recorded.
func TestMeasure_CrashIsNotAKill(t *testing.T) {
	h := measureHarness(t)
	g := loadMeasured(h)
	in := h.inst("s")
	h.release(g)
	h.exitChild(in.iid, instance.ExitStatus{Code: 139, Reason: string(agentproto.ExitCrashed) + ": segfault"})
	h.step(evViewChanged{})
	if r := measuredRow(t, h, measuredID); len(r.Kills) != 0 {
		t.Fatalf("kills %+v", r.Kills)
	}
}

// The peak the node gave up is stored when the instance ends, and the
// highest over cycles is kept.
func TestMeasure_PeakAtTheEndOfACycle(t *testing.T) {
	h := measureHarness(t)
	for _, gave := range []int{900, 600} {
		g := loadMeasured(h)
		h.view.modify("a", func(n *core.Node) { n.FreeMiB -= gave })
		h.viewChanged()
		h.release(g)
		h.view.modify("a", func(n *core.Node) { n.FreeMiB += gave })
		unloadSettled(h)
	}
	r := measuredRow(t, h, measuredID)
	if r.PeakMiB != 900 || r.LastPeakMiB != 600 || r.Loads != 2 || r.PeakAt.IsZero() {
		t.Fatalf("%+v", r)
	}
}

// A waiting entry whose plan read a row that changed is planned again.
func TestMeasure_ChangedRowMakesTheWaitingPlanOld(t *testing.T) {
	h, sv := measureHarnessView(t)
	h.holdScripts = true
	h.request("s")
	if len(h.heldScripts) != 1 {
		t.Fatalf("held %d runs", len(h.heldScripts))
	}
	delete(sv.facts, "a") // its agent goes after the run: the entry waits
	h.step(h.runScript(h.heldScripts[0]))
	e := h.c.entries["s"]
	if e == nil || e.script == nil || e.script.reads == nil {
		t.Fatalf("entry %+v", e)
	}
	if seen, ok := e.script.reads[measuredID]; !ok || seen != 0 {
		t.Fatalf("reads %v", e.script.reads)
	}
	n := len(h.heldScripts)
	// an unrelated row changes nothing
	h.c.putMeasure(measure.Row{ID: measure.ID{Key: "other", Node: "a", Engine: "fake", Digest: "files:d1"}})
	h.step(evTick{})
	if len(h.heldScripts) != n {
		t.Fatal("an unrelated row made the plan old")
	}
	h.c.putMeasure(measure.Row{ID: measuredID, PeakMiB: 5000})
	h.step(evTick{})
	if len(h.heldScripts) != n+1 {
		t.Fatalf("runs %d, want %d: the plan was not made old", len(h.heldScripts), n+1)
	}
}

// A run that read a row which changed while it ran is old when it comes.
func TestMeasure_RowChangedDuringTheRun(t *testing.T) {
	h, sv := measureHarnessView(t)
	h.holdScripts = true
	h.request("s")
	run := h.heldScripts[0]
	delete(sv.facts, "a")
	h.c.putMeasure(measure.Row{ID: measuredID, PeakMiB: 5000}) // after the snapshot was taken
	h.step(h.runScript(run))
	if e := h.c.entries["s"]; e == nil || !e.script.stale {
		t.Fatal("the plan of a stale read is not old")
	}
}

// Figures survive a restart: measured() and the known peak come back.
func TestMeasure_Restart(t *testing.T) {
	db, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st, err := measure.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	h := measureHarness(t)
	h.c.restoreMeasures(st)
	g := loadMeasured(h, "x = 4700")
	h.view.modify("a", func(n *core.Node) { n.FreeMiB -= 5100 })
	h.viewChanged()
	h.release(g)
	h.unloadNow("s")
	applyMeasureOps(st, h.c.takeNeedOps(), h.c.log)
	known := h.c.scriptPeaks[scriptPeakKey("s", h.c.kinds["a"], "b1")]
	if known != 5100 {
		t.Fatalf("known peak %d", known)
	}

	h2 := measureHarness(t)
	h2.c.restoreMeasures(st)
	r := measuredRow(t, h2, measuredID)
	if r.PeakMiB != 5100 || r.Loads != 1 || !strings.Contains(string(r.Reduced), `"total_mib":4700`) {
		t.Fatalf("restored %+v %s", r.ID, r.ScriptDoc())
	}
	if got := h2.c.scriptPeaks[scriptPeakKey("s", h.c.kinds["a"], "b1")]; got != known {
		t.Fatalf("known peak after restart %d, want %d", got, known)
	}
	h2.request("s")
	if n := h2.lastGeneric().Spec.ExpectMiB; n != 5100 {
		t.Fatalf("after the restart the plan expects %d MiB, want the stored peak 5100", n)
	}
}

// A plan without measure_key keeps its rows under the profile's own key,
// and a role that does not serve gets its own row.
func TestMeasure_DefaultKeyAndEveryRole(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("two", `
def plan(req, fleet):
    e = engine("fake")
    w = role("d", e, program = "serve", args = ["--port", PORT], needs = mem(device_mib = 1000), name = "w")
    s = role("a", e, program = "serve", args = ["--port", PORT, "--peer", addr("w")], needs = mem(device_mib = 2000), name = "s", serves = True)
    return plan([w, s], api = "chat")
`)
	w := h.request("two")
	h.step(evWorkersLaunched{iid: h.inst("two").iid, res: WorkerResult{LaunchIDs: map[core.NodeID]string{"d": "l-d"},
		Addrs: map[core.NodeID]string{"d": "192.0.2.3:50100"}}})
	if g := h.lastGeneric(); g.LogFilter != nil {
		t.Fatal("a filter without log_match")
	}
	h.healthy("two")
	h.release(h.granted(w))
	for node, want := range map[string]int64{"a": 2000, "d": 1000} {
		r := measuredRow(t, h, measure.ID{Key: "profile:two", Node: node, Engine: "fake", Digest: "files:d1"})
		if r.Need.DeviceMiB != want || r.Loads != 1 {
			t.Fatalf("%s: %+v", node, r)
		}
	}
	// a kill of the worker goes into the worker's row
	in := h.inst("two")
	h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "d", Role: "w", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitWatchdog}}})
	r := measuredRow(t, h, measure.ID{Key: "profile:two", Node: "d", Engine: "fake", Digest: "files:d1"})
	if len(r.Kills) != 1 || r.Kills[0].Need.DeviceMiB != 1000 {
		t.Fatalf("worker row %+v", r)
	}
	if r := measuredRow(t, h, measure.ID{Key: "profile:two", Node: "a", Engine: "fake", Digest: "files:d1"}); len(r.Kills) != 0 {
		t.Fatalf("serving row got the kill %+v", r)
	}
}

// The script view of a row is what the stored row says.
func TestMeasure_ScriptSeesTheRow(t *testing.T) {
	h := measureHarness(t)
	h.c.putMeasure(measure.Row{ID: measuredID, PeakMiB: 4321, Loads: 3})
	doc := h.c.meas.rows[measuredID].doc
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil || m["peak_mib"] != float64(4321) || m["loads"] != float64(3) {
		t.Fatalf("%s %v", doc, err)
	}
	h.request("s")
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4321 {
		t.Fatalf("expects %d", n)
	}
}

// runHeld runs the held script runs in order and returns how many ran.
func runHeld(h *harness, from int) int {
	h.t.Helper()
	n := 0
	for ; from < len(h.heldScripts); from++ {
		h.step(h.runScript(h.heldScripts[from]))
		n++
	}
	return n
}

// A measurement never touches a loaded instance: its own on_ready result
// changes the row its plan read, and nothing happens to it (no new plan,
// no unload, no relaunch). The next load plans with the new figure, and
// the writes stop: plan, load, ready write, then quiet.
func TestMeasure_ReadyInstanceIsNotStaleAndNothingLoops(t *testing.T) {
	h := measureHarness(t)
	h.holdScripts = true
	w := h.request("s")
	if runHeld(h, 0) != 1 {
		t.Fatal("no script run")
	}
	h.lastGeneric().LogFilter.Feed("x = 4600")
	launches := len(h.generics)
	h.healthy("s")
	g := h.granted(w)
	in := h.inst("s")
	if r := measuredRow(t, h, measuredID); !strings.Contains(string(r.Reduced), `"total_mib":4600`) {
		t.Fatalf("reduced %s", r.Reduced)
	}
	h.c.takeNeedOps()
	// a second request is served by the same instance; time passes
	w2 := h.request("s")
	g2 := h.granted(w2)
	h.advance(10 * time.Minute)
	if len(h.heldScripts) != 1 || len(h.generics) != launches || h.inst("s") != in || in.state != stReady {
		t.Fatalf("the instance was touched: runs %d, launches %d, state %v", len(h.heldScripts), len(h.generics), in.state)
	}
	if ops := measureOps(h); len(ops) != 0 {
		t.Fatalf("writes while serving: %+v", ops)
	}
	h.release(g)
	h.release(g2)
	unloadSettled(h)
	h.c.takeNeedOps()

	// the next load reads the new figure
	w = h.request("s")
	if runHeld(h, 1) != 1 {
		t.Fatal("the next load did not plan")
	}
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4600 {
		t.Fatalf("the next load expects %d MiB, want the logged 4600", n)
	}
	h.lastGeneric().LogFilter.Feed("x = 4600")
	h.healthy("s")
	g = h.granted(w)
	if ops := measureOps(h); len(ops) != 2 { // ready, then the reducer's result
		t.Fatalf("writes of the second load: %+v", ops)
	}
	h.advance(10 * time.Minute)
	if len(h.heldScripts) != 2 || len(measureOps(h)) != 0 {
		t.Fatalf("after ready: %d runs, writes %+v: the write made a loop", len(h.heldScripts), measureOps(h))
	}
	h.release(g)
}

// The plan check and the status show each role's row and the key.
func TestMeasure_PlanCheckAndStatusShowTheRow(t *testing.T) {
	h := measureHarness(t)
	g := loadMeasured(h, "x = 4500")
	in := h.inst("s")
	v := h.c.instScriptView(in)
	if v.MeasureKey != "fake-k" || v.Roles[0].Measurement == nil || v.Roles[0].Measurement.Loads != 1 ||
		!strings.Contains(v.Roles[0].Measurement.Reduced, "4500") || v.Roles[0].Measurement.NeedDeviceMiB != 4000 {
		t.Fatalf("status view %+v %+v", v, v.Roles[0].Measurement)
	}
	plan := in.script.plan
	p := in.prof
	h.release(g)
	unloadSettled(h)
	rep := h.c.scriptDryPlan(p, &plan, nil, 0)
	if rep.Script == nil || rep.Script.MeasureKey != "fake-k" || rep.Script.Roles[0].Measurement == nil || rep.Script.Roles[0].Measurement.PeakMiB != 0 ||
		rep.Script.Roles[0].Measurement.Loads != 1 {
		t.Fatalf("plan view %+v", rep.Script)
	}
	doc := h.c.measurements("", 10)
	if doc.Total != 1 || len(doc.Rows) != 1 || doc.Rows[0].Key != "fake-k" {
		t.Fatalf("list %+v", doc)
	}
	if doc := h.c.measurements("other", 10); doc.Total != 0 || len(doc.Rows) != 0 {
		t.Fatalf("other key %+v", doc)
	}
}

// A plan's measure_key, not the profile's name, holds the figures: a
// profile of another name with the same key plans with them (a twin's
// swap of names loses nothing); without a key they stay with the name.
func TestMeasure_ExplicitKeySurvivesARename(t *testing.T) {
	h := measureHarness(t)
	h.release(loadMeasured(h, "x = 4700"))
	unloadSettled(h)
	h.scripted("s-renamed", measuredScript)
	w := h.request("s-renamed")
	if n := h.lastGeneric().Spec.ExpectMiB; n != 4700 {
		t.Fatalf("the renamed profile expects %d MiB, want the figure under the key, 4700", n)
	}
	h.lastGeneric().LogFilter.Feed("x = 4700")
	h.healthy("s-renamed")
	h.release(h.granted(w))
	if r := measuredRow(t, h, measuredID); r.Loads != 2 || r.Profile != "s-renamed" {
		t.Fatalf("row %+v", r)
	}
}
