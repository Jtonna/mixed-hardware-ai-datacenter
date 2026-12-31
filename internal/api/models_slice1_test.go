package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
)

// Models slice 1 (M1, read additions): ttl_s on every profile row of
// /api/profiles and /api/models, added_at per file, disk.host, the runs list
// filtered on a model file and bench.reports in the catalog entry.
func TestModelsSlice1_ReadAdditions_ModelFiles(t *testing.T) {
	e := benchOn(t, newModelEnv(t, chatOK))
	cfg := e.sched.Config()
	models := t.TempDir()
	os.WriteFile(filepath.Join(models, "a.gguf"), make([]byte, 4096), 0o644)
	when := time.Date(2026, 11, 4, 9, 30, 0, 0, time.UTC)
	os.Chtimes(filepath.Join(models, "a.gguf"), when, when)
	cfg.ModelsDir = models
	ten := 10 * time.Minute
	cfg.Profiles["gamma"].TTL = &ten

	// benchmark runs: r1 completed on a.gguf, r2 failed on a.gguf, r3
	// completed with a step recorded without its file (profile alpha), r4
	// completed on another file
	st := e.api.opts.BenchStore
	run := func(id, state, file, profile string, at int64) {
		if err := st.CreateRun(&bench.Run{ID: id, SuiteID: "s", State: state, QueuedAt: at}); err != nil {
			t.Fatal(err)
		}
		if err := st.AddStep(&bench.Step{RunID: id, BenchmarkID: "b", Profile: profile, ModelFile: file, State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	run("r1", bench.RunCompleted, "a.gguf", "alpha", 1)
	run("r2", bench.RunFailed, "a.gguf", "alpha", 2)
	run("r3", bench.RunCompleted, "", "alpha", 3)
	run("r4", bench.RunCompleted, "g.gguf", "gamma", 4)
	e.api.catalogDirty(true)

	// /api/profiles: the effective idle unload in seconds, 0 = never
	var profs struct{ Profiles []map[string]any }
	if err := json.Unmarshal([]byte(body(t, e.get("/api/profiles"))), &profs); err != nil {
		t.Fatal(err)
	}
	ttl := map[string]any{}
	for _, p := range profs.Profiles {
		ttl[p["id"].(string)] = p["ttl_s"]
	}
	if ttl["alpha"] != 0.0 || ttl["gamma"] != 600.0 || ttl["beta:64k"] != 0.0 {
		t.Errorf("/api/profiles ttl_s: %v", ttl)
	}

	// /api/models
	var doc struct {
		Disk   map[string]any
		Models []map[string]any
	}
	if err := json.Unmarshal([]byte(body(t, e.get("/api/models"))), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Disk["host"] != "host-1" {
		t.Errorf("disk.host: %v", doc.Disk)
	}
	by := map[string]map[string]any{}
	for _, m := range doc.Models {
		by[m["key"].(string)] = m
	}
	a, g, b := by["a.gguf"], by["g.gguf"], by["b.gguf"]
	if a == nil || g == nil || b == nil {
		t.Fatalf("models %v", by)
	}
	if a["added_at"] != float64(when.UnixMilli()) {
		t.Errorf("a.gguf added_at %v, want %d", a["added_at"], when.UnixMilli())
	}
	if v, has := b["added_at"]; !has || v != nil {
		t.Errorf("a missing file: added_at %v (present %v), want null", v, has)
	}
	if r := a["profiles"].([]any)[0].(map[string]any); r["ttl_s"] != 0.0 {
		t.Errorf("a.gguf profile row: %v", r)
	}
	if r := g["profiles"].([]any)[0].(map[string]any); r["ttl_s"] != 600.0 {
		t.Errorf("g.gguf profile row: %v", r)
	}
	if bm, _ := a["bench"].(map[string]any); bm == nil || bm["reports"] != 2.0 {
		t.Errorf("a.gguf bench: %v (want reports 2: r1 and r3)", a["bench"])
	}
	if bm, _ := g["bench"].(map[string]any); bm == nil || bm["reports"] != 1.0 {
		t.Errorf("g.gguf bench: %v", g["bench"])
	}
	if b["bench"] != nil {
		t.Errorf("b.gguf bench: %v", b["bench"])
	}

	// /api/bench/runs?model=
	ids := func(q string) []string {
		var d struct{ Runs []bench.Run }
		code, raw, _ := e.do("GET", "/api/bench/runs"+q, "")
		if code != 200 || json.Unmarshal([]byte(raw), &d) != nil {
			t.Fatalf("%s: %d %s", q, code, raw)
		}
		var out []string
		for _, r := range d.Runs {
			out = append(out, r.ID)
		}
		slices.Sort(out)
		return out
	}
	if got := ids("?model=a.gguf"); !slices.Equal(got, []string{"r1", "r2", "r3"}) {
		t.Errorf("?model=a.gguf: %v", got)
	}
	if got := ids("?model=a.gguf&state=completed"); !slices.Equal(got, []string{"r1", "r3"}) {
		t.Errorf("?model=a.gguf&state=completed: %v", got)
	}
	if got := ids("?model=none.gguf"); len(got) != 0 {
		t.Errorf("?model=none.gguf: %v", got)
	}
	if got := ids(""); len(got) != 4 {
		t.Errorf("no filter: %v", got)
	}
}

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
