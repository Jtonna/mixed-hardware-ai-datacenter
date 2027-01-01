package bench

import (
	"slices"
	"strings"
	"testing"
)

const coldLoadRecipe = `{"id":"cold-load","name":"Cold load","inputs":{"ctx":8192,"placement":"any:2"},
	"phases":[{"type":"load"},{"type":"requests","requests":[{"name":"q","prompt":"hi","max_tokens":8,"stream":true}]},{"type":"unload"}]}`

func ptrInt(n int) *int { return &n }

// pastUse is one use of the recipe cold-load as a group of an older version
// ran it: the recipe's phases on a generated profile, with what was applied.
func pastUse(id, name, profile, inputs string) string {
	return `{"id":"` + id + `","name":"` + name + `","profile":"` + profile + `","recipe":"cold-load","applied_inputs":` + inputs + `,
		"phases":[{"type":"load"},{"type":"requests","requests":[{"name":"q","prompt":"hi","max_tokens":8,"stream":true}]},{"type":"unload"}]}`
}

// pastRecipeRun is a finished run of the group g as an older version, which
// ran recipes, left it: the steps of the group's recipes with the results of
// a run of the same phases on the profile gemma, stored with their
// measurements. The steps in refused keep that reason and no result.
func pastRecipeRun(t *testing.T, tm *testMgr, g string, refused map[int]string) *Run {
	t.Helper()
	tm.bench(`{"id":"past","profile":"gemma","phases":[{"type":"load"},{"type":"requests","requests":[{"name":"q","prompt":"hi","max_tokens":8,"stream":true}]},{"type":"unload"}]}`)
	no := false
	q, err := tm.m.EnqueueBenchmark("past", BenchRunOptions{OnlyWhenIdle: &no})
	if err != nil {
		t.Fatal(err)
	}
	did := tm.finished(q.ID).Steps[0]
	r := tm.finished(tm.run(g).ID)
	for i := range r.Steps {
		st := &r.Steps[i]
		if st.Spec == nil || st.Spec.Applied == nil {
			continue
		}
		if why, ok := refused[i]; ok {
			st.Reason = why
		} else {
			st.Outcome, st.Reason, st.ModelFile = OutcomeReady, "", st.Spec.Applied.Model
			st.Phases, st.Requests = slices.Clone(did.Phases), slices.Clone(did.Requests)
		}
		if err := tm.store.UpdateStep(st); err != nil {
			t.Fatal(err)
		}
		if err := tm.store.ReplaceStepMeasurements(st); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// A recipe, in a group or alone, is refused before anything loads; the
// entries of the group that name a profile run. Its definition stays.
func TestRecipesAreRefusedBeforeALoad(t *testing.T) {
	api := newFake().prof("gemma", fakeProf{})
	tm := newTestMgr(t, api)
	tm.stored(coldLoadRecipe)
	tm.bench(`{"id":"plain","profile":"gemma","phases":[{"type":"load"},{"type":"unload"}]}`)
	tm.storedSuite(`{"id":"g","cooldown_s":0,"only_when_idle":false,"benchmarks":[{"benchmark":"cold-load","inputs":{"model":"a.gguf"}},"plain"]}`)
	r := tm.finished(tm.run("g").ID)
	if len(r.Steps) != 2 || r.Steps[0].Outcome != OutcomeRefused || !strings.Contains(r.Steps[0].Reason, "is a recipe, which made its own profile") || r.Steps[1].Outcome != OutcomeReady {
		t.Fatalf("%+v", r.Steps)
	}
	if len(api.loads) != 1 || len(api.loads["gemma"]) != 1 {
		t.Fatalf("loads %v", api.loads)
	}
	// alone: the same refusal, and nothing more is loaded
	no := false
	q, err := tm.m.EnqueueBenchmark("cold-load", BenchRunOptions{OnlyWhenIdle: &no})
	if err != nil {
		t.Fatal(err)
	}
	if r := tm.finished(q.ID); len(r.Steps) != 1 || r.Steps[0].Outcome != OutcomeRefused || !strings.Contains(r.Steps[0].Reason, "is a recipe") || len(api.loads["gemma"]) != 1 {
		t.Fatalf("%+v %v", r.Steps, api.loads)
	}
	if b, err := tm.store.GetBenchmark("cold-load"); err != nil || b == nil {
		t.Fatalf("the recipe's definition: %v", err)
	}
}

// A context_fill phase cannot run on a profile this version runs: the step
// is refused before a load.
func TestContextFillIsRefusedBeforeALoad(t *testing.T) {
	api := newFake().prof("gemma", fakeProf{})
	tm := newTestMgr(t, api)
	tm.bench(`{"id":"fill","profile":"gemma","phases":[{"type":"load"},{"type":"context_fill","fill_pct":50},{"type":"unload"}]}`)
	no := false
	q, err := tm.m.EnqueueBenchmark("fill", BenchRunOptions{OnlyWhenIdle: &no})
	if err != nil {
		t.Fatal(err)
	}
	r := tm.finished(q.ID)
	if len(r.Steps) != 1 || r.Steps[0].Outcome != OutcomeRefused || !strings.Contains(r.Steps[0].Reason, "context_fill") || len(api.loads) != 0 {
		t.Fatalf("%+v, loads %v", r.Steps, api.loads)
	}
}

// The runs of recipes an older version made stay readable: the measurements
// under the recipe, with the variant and the inputs, and the run in the
// recipe's list.
func TestPastRecipeRunsStayReadable(t *testing.T) {
	tm := newTestMgr(t, newFake().prof("gemma", fakeProf{}))
	tm.stored(coldLoadRecipe)
	tm.storedSuite(`{"id":"outer","cooldown_s":0,"only_when_idle":false,"benchmarks":[` + strings.Join([]string{
		pastUse("cold-load.aaaaaa", "Cold load (g.gguf, 8k, any:2, thinking off)", "bench-g-any2-8k-nothink", `{"model":"g.gguf","ctx":8192,"placement":"any:2","thinking":false}`),
		pastUse("cold-load.bbbbbb", "Cold load (a.gguf, 4k, all)", "bench-a-all-4k", `{"model":"a.gguf","ctx":4096,"placement":"all"}`),
		pastUse("cold-load.cccccc", "Cold load (a.gguf, 4k, any:4)", "bench-a-any4-4k", `{"model":"a.gguf","ctx":4096,"placement":"any:4"}`),
	}, ",") + `]}`)
	r := pastRecipeRun(t, tm, "outer", map[int]string{2: "any 4 zones: only 3 can take a load now"})
	s0 := r.Steps[0]
	if s0.Profile != "bench-g-any2-8k-nothink" || s0.Name != "Cold load (g.gguf, 8k, any:2, thinking off)" || !strings.HasPrefix(s0.BenchmarkID, "cold-load.") {
		t.Fatalf("step 0: %+v", s0)
	}
	ms, err := tm.store.RunMeasurements(r.ID, MeasureQuery{Step: ptrInt(0), Metrics: []string{"load_s", "ttft_ms"}})
	if err != nil || len(ms) != 2 {
		t.Fatalf("%v %+v", err, ms)
	}
	for _, m := range ms {
		if m.BenchmarkID != "cold-load" || m.Variant != s0.BenchmarkID || m.Ctx != 8192 || m.Placement != "any:2" || m.Conditions["thinking_input"] != "off" {
			t.Errorf("%+v", m)
		}
	}
	for _, f := range []MeasureFilter{{Benchmark: "cold-load", Placement: "all"}, {Variant: s0.BenchmarkID}, {Ctx: 8192}} {
		f.Metrics = []string{"load_s"}
		if rows, err := tm.store.QueryMeasurements(f); err != nil || len(rows) != 1 {
			t.Errorf("history by %+v: %v %+v", f, err, rows)
		}
	}
	if runs, _ := tm.store.ListRuns(RunFilter{Benchmark: "cold-load"}); len(runs) != 1 || runs[0].ID != r.ID {
		t.Fatalf("runs of the recipe: %+v", runs)
	}
}
