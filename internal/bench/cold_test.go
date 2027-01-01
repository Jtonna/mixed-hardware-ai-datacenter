package bench

import (
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
)

// A stored load phase with the cold option still runs; its result says that it
// was not verified, and why. A load without it has no cold block.
func TestStoredColdPhaseRunsUnverified(t *testing.T) {
	api := newFake().prof("gemma", fakeProf{})
	tm := newTestMgr(t, api)
	r := tm.runStored(`{"id":"b","profile":"gemma","phases":[{"type":"load","cold":true},{"type":"unload"},{"type":"load"},{"type":"unload"}]}`)
	if r.State != RunCompleted || len(r.Steps) != 1 || r.Steps[0].Outcome != OutcomeReady || len(r.Steps[0].Phases) != 4 {
		t.Fatalf("%s %s %+v", r.State, r.Error, r.Steps)
	}
	c := r.Steps[0].Phases[0].Cold
	if c == nil || !c.Requested || c.Verified || c.Reason != "this version does not empty file caches" {
		t.Fatalf("%+v", c)
	}
	if r.Steps[0].Phases[2].Cold != nil || len(api.loads["gemma"]) != 2 {
		t.Fatalf("%+v %v", r.Steps[0].Phases[2].Cold, api.loads)
	}
}

// stored writes a definition into the store as an older version saved it,
// without the checks of a write.
func (tm *testMgr) stored(js string) {
	tm.t.Helper()
	b, err := benchspec.ParseBenchmarkJSON([]byte(js))
	if err != nil {
		tm.t.Fatal(err)
	}
	if b.Name == "" {
		b.Name = b.ID
	}
	if err := tm.store.SaveBenchmark(b, SourceAPI, 1); err != nil {
		tm.t.Fatal(err)
	}
}

// storedSuite is stored for a group.
func (tm *testMgr) storedSuite(js string) {
	tm.t.Helper()
	s, err := benchspec.ParseSuiteJSON([]byte(js))
	if err != nil {
		tm.t.Fatal(err)
	}
	if s.Name == "" {
		s.Name = s.ID
	}
	if err := tm.store.SaveSuite(s, SourceAPI, 1); err != nil {
		tm.t.Fatal(err)
	}
}

// runStored is runOne for a stored definition (id "b").
func (tm *testMgr) runStored(js string) *Run {
	tm.t.Helper()
	tm.stored(js)
	tm.suite(`{"id":"s","benchmarks":["b"],"cooldown_s":0,"only_when_idle":false}`)
	return tm.finished(tm.run("s").ID)
}

func templateJSON(t *testing.T, id string) []byte {
	t.Helper()
	tp, ok := benchspec.TemplateByID(id)
	if !ok {
		t.Fatalf("no template %q", id)
	}
	return tp.Benchmark
}
