//go:build linux

package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// The cap a call asks for (at most the scheduler's cap) is the tool's
// RLIMIT_DATA, soft and hard; without one the tool gets the cap.
func TestProbe_MemoryCapIsTheToolsLimit(t *testing.T) {
	_, ph := probeStore(t, nil, nil)
	out, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"id"}, 1500)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if l := limitOf(t, m, "data"); l[0] != 1500<<20 || l[1] != 1500<<20 {
		t.Fatalf("data limit %v, want 1500 MiB", l)
	}
	out, _ = ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"id"}, 0)
	json.Unmarshal(out, &m)
	if l := limitOf(t, m, "data"); l[0] != DefaultProbeMemoryMiB<<20 {
		t.Fatalf("data limit without a cap %v, want the default", l)
	}
}

// A helper job measures its tool's peak and its history record and log
// line carry it (in MiB, rounded up).
func TestHelpers_JobMeasuresTheToolsPeak(t *testing.T) {
	s, _ := asyncScheduler(t)
	fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
	s.opts.Workers = fl
	s.async.begin("k")
	ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: helperReq("a"), spec: helperJobSpec()})
	if ev.err != nil || ev.peakKiB <= 0 {
		t.Fatalf("peak %d KiB, err %v", ev.peakKiB, ev.err)
	}
	h, _ := scriptHarness(t)
	h.step(helperWantedOn("k", "s1", "a"))
	h.step(evHelperProbed{job: h.helperRuns[0].job, peakKiB: 3*1024*1024 + 1})
	recs := h.histTypes(history.TProbeHelpers)
	if len(recs) != 2 || recs[1].Data["peak_mib"] != int64(3073) || !strings.Contains(recs[1].Summary, "peak was 3073 MiB") {
		t.Fatalf("%+v", recs)
	}
}
