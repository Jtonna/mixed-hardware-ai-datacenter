package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
)

// The kind: llama path of learned needs, recorded before the measurement
// store for script profiles was added (step R5) and compared after: a
// measured load, a memory kill of a worker and of the host, peak cycles with
// the reserve on, and a restart from the store. What is compared is what
// leaves the core: the rows the store holds, the queued store writes, the
// history events and the learned needs the status shows. The golden file is
// written with POTLUCK_UPDATE_R5_GOLDEN=1.

const r5GoldenFile = "r5-llama-golden.json"

type r5Scenario struct {
	Name    string            `json:"name"`
	Stored  json.RawMessage   `json:"stored"`
	Ops     []json.RawMessage `json:"ops"`
	History []json.RawMessage `json:"history"`
	Learned json.RawMessage   `json:"learned"`
}

func r5JSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return b
}

// r5Capture runs one scenario on a fresh store and records what left the core.
func r5Capture(t *testing.T, name string, run func(st *needstore.Store, rec *opRecorder) *harness) r5Scenario {
	t.Helper()
	st := openNeedStore(t)
	var ops []json.RawMessage
	rec := &opRecorder{st: st, ops: &ops, t: t}
	h := run(st, rec)
	sc := r5Scenario{Name: name, Ops: ops}
	recs, skipped, err := st.All()
	if err != nil || len(skipped) > 0 {
		t.Fatalf("%s: all %v skipped %+v", name, err, skipped)
	}
	sc.Stored = r5JSON(t, recs)
	for _, e := range h.histLog {
		sc.History = append(sc.History, r5JSON(t, map[string]any{"type": e.Type, "severity": e.Severity, "profile": e.Profile,
			"summary": e.Summary, "nodes": e.Nodes, "data": e.Data}))
	}
	sc.Learned = r5JSON(t, h.c.learnedNeeds())
	return sc
}

// opRecorder records every write the core queued, in order, and applies it.
type opRecorder struct {
	st  NeedStore
	ops *[]json.RawMessage
	t   *testing.T
}

func (r *opRecorder) record(h *harness) {
	for _, op := range h.c.takeNeedOps() {
		*r.ops = append(*r.ops, r5JSON(r.t, map[string]any{"shape": op.shape, "rec": op.rec, "last_file": op.lastFile}))
		applyNeedOps(r.st, []needOp{op}, h.c.log)
	}
}

func TestR5_LlamaLearnedNeedsGolden(t *testing.T) {
	var got []r5Scenario

	got = append(got, r5Capture(t, "measured-load-then-restart", func(st *needstore.Store, rec *opRecorder) *harness {
		mk := func() *harness {
			h := newHarness(t).nodes(psNode("a", 2, 12400))
			h.llama("m", 8000, func(p *core.Profile) { p.Ctx = 65536 })
			h.c.buildRelease, h.c.llamaBuild = "0.1.3", "aaaaaaa1"
			h.c.releaseBuild = func(rel string) string { return map[string]string{"0.1.3": "aaaaaaa1"}[rel] }
			return h
		}
		h := mk()
		h.c.restoreNeeds(st)
		rec.record(h)
		w := h.request("m")
		setLoad(h, "m", rpcDev(addrA, 7400, 500, 300))
		h.healthy("m")
		h.release(h.granted(w))
		rec.record(h)
		h.unloadNow("m")
		rec.record(h)
		h2 := mk()
		h2.advance(time.Hour)
		h2.c.restoreNeeds(st)
		h2.viewChanged()
		rec.record(h2)
		h2.histLog = append(h.histLog, h2.histLog...)
		return h2
	}))

	got = append(got, r5Capture(t, "worker-oom-kill", func(st *needstore.Store, rec *opRecorder) *harness {
		h := agentsHarness(t)
		h.c.restoreNeeds(st)
		rec.record(h)
		h.request("m")
		h.launched(readyIDs())
		in := h.inst("m")
		ch := h.children[in.iid]
		ch.exit(instance.ExitStatus{Code: -1, Signal: "aborted"})
		delete(h.children, in.iid)
		h.step(evExited{iid: in.iid, status: <-ch.exitCh, workers: []WorkerReport{
			{IID: in.iid, Node: "a", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitOOMKill}}}})
		rec.record(h)
		return h
	}))

	got = append(got, r5Capture(t, "worker-watchdog-while-loading", func(st *needstore.Store, rec *opRecorder) *harness {
		h := agentsHarness(t)
		h.c.restoreNeeds(st)
		rec.record(h)
		h.request("m")
		h.launched(readyIDs())
		in := h.inst("m")
		_, _ = h.c.need(in.prof)
		h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "a", Addr: "192.0.2.2:50052",
			Exit: &agentproto.ExitInfo{Reason: agentproto.ExitWatchdog, Message: "MemAvailable fell below 1000 MiB"}}})
		h.step(evTick{})
		rec.record(h)
		return h
	}))

	got = append(got, r5Capture(t, "peak-cycles-reserve-on", func(st *needstore.Store, rec *opRecorder) *harness {
		h := newHarness(t).nodes(psNode("a", 2, 12400))
		h.cfg.Defaults.FillReserveKiBPerToken = 8
		h.llama("m", 8000, func(p *core.Profile) { p.Ctx = 65536 })
		h.c.restoreNeeds(st)
		rec.record(h)
		for _, c := range []struct {
			gave   int
			normal bool
		}{{9500, true}, {8900, false}, {8700, true}} {
			cycle(h, c.gave, c.normal)
			rec.record(h)
		}
		h.advance(time.Hour)
		return h
	}))

	path := filepath.Join("testdata", r5GoldenFile)
	if os.Getenv("POTLUCK_UPDATE_R5_GOLDEN") == "1" {
		b, err := json.MarshalIndent(got, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", path)
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the golden: %v (write it with POTLUCK_UPDATE_R5_GOLDEN=1)", err)
	}
	var want []r5Scenario
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) {
		t.Fatalf("%d scenarios, golden has %d", len(got), len(want))
	}
	for i := range want {
		w, g := r5JSON(t, want[i]), r5JSON(t, got[i])
		if string(w) != string(g) {
			t.Errorf("scenario %s differs from the golden:\n got  %s\n want %s", want[i].Name, g, w)
		}
	}
}
