package api

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
)

// The same additions with profiles that have no model file: their rows carry
// ttl_s under their own entries, and the files of the folder their date and
// their reports.
func TestModelsSlice1_ReadAdditions(t *testing.T) {
	e := benchEnv(t)
	cfg := e.sched.Config()
	models := t.TempDir()
	when := time.Date(2026, 11, 4, 9, 30, 0, 0, time.UTC)
	for _, f := range []string{"a.gguf", "b.gguf", "g.gguf"} {
		os.WriteFile(filepath.Join(models, f), make([]byte, 4096), 0o644)
		os.Chtimes(filepath.Join(models, f), when, when)
	}
	cfg.ModelsDir = models
	ten := 10 * time.Minute
	cfg.Profiles["gamma"].TTL = &ten
	st := e.api.opts.BenchStore
	for i, r := range [][3]string{{"r1", bench.RunCompleted, "a.gguf"}, {"r2", bench.RunFailed, "a.gguf"}, {"r3", bench.RunCompleted, "a.gguf"}, {"r4", bench.RunCompleted, "g.gguf"}} {
		if err := st.CreateRun(&bench.Run{ID: r[0], SuiteID: "s", State: r[1], QueuedAt: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
		if err := st.AddStep(&bench.Step{RunID: r[0], BenchmarkID: "b", Profile: "alpha", ModelFile: r[2], State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	e.api.catalogDirty(true)

	ttl := map[string]any{}
	for _, p := range getJSONBody(t, e, "/api/profiles")["profiles"].([]any) {
		ttl[p.(map[string]any)["id"].(string)] = p.(map[string]any)["ttl_s"]
	}
	if ttl["alpha"] != 0.0 || ttl["gamma"] != 600.0 || ttl["beta:64k"] != 0.0 {
		t.Errorf("/api/profiles ttl_s: %v", ttl)
	}
	doc := getJSONBody(t, e, "/api/models")
	if h := doc["disk"].(map[string]any)["host"]; h != "host-1" {
		t.Errorf("disk.host: %v", h)
	}
	by := map[string]map[string]any{}
	for _, m := range doc["models"].([]any) {
		by[m.(map[string]any)["key"].(string)] = m.(map[string]any)
	}
	for _, k := range []string{"a.gguf", "b.gguf", "g.gguf", "command:alpha", "command:gamma"} {
		if by[k] == nil {
			t.Fatalf("no %s in %v", k, by)
		}
	}
	if a := by["a.gguf"]; a["added_at"] != float64(when.UnixMilli()) {
		t.Errorf("a.gguf added_at %v, want %d", a["added_at"], when.UnixMilli())
	}
	for k, want := range map[string]float64{"command:alpha": 0, "command:gamma": 600} {
		if r := by[k]["profiles"].([]any)[0].(map[string]any); r["ttl_s"] != want {
			t.Errorf("%s profile row: %v", k, r)
		}
	}
	for k, want := range map[string]float64{"a.gguf": 2, "g.gguf": 1} { // completed runs only
		if bm, _ := by[k]["bench"].(map[string]any); bm == nil || bm["reports"] != want {
			t.Errorf("%s bench: %v, want reports %v", k, by[k]["bench"], want)
		}
	}
	if by["b.gguf"]["bench"] != nil {
		t.Errorf("b.gguf bench: %v", by["b.gguf"]["bench"])
	}
	for q, want := range map[string][]string{"?model=a.gguf": {"r1", "r2", "r3"}, "?model=a.gguf&state=completed": {"r1", "r3"}, "?model=none.gguf": nil, "": {"r1", "r2", "r3", "r4"}} {
		var got []string
		for _, r := range getJSONBody(t, e, "/api/bench/runs"+q)["runs"].([]any) {
			got = append(got, r.(map[string]any)["id"].(string))
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("runs %q: %v, want %v", q, got, want)
		}
	}
}
