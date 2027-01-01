package main

import (
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	_ "modernc.org/sqlite"
)

// startOn starts the scheduler on data, waits for its listen
// address, and returns it with a stop function.
func startOn(t *testing.T, data string) (addr string, logs *syncBuf, stop func() int) {
	t.Helper()
	logs = &syncBuf{}
	sigs := make(chan os.Signal, 2)
	done := make(chan int, 1)
	boot := config.Bootstrap{Listen: "127.0.0.1:0", DataDir: data, ModelsDir: t.TempDir()}
	go func() { done <- serveUntil(boot, slog.New(slog.NewTextHandler(logs, nil)), sigs) }()
	re := regexp.MustCompile(`listen=(127\.0\.0\.1:\d+)`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if m := re.FindStringSubmatch(logs.String()); m != nil {
			addr = m[1]
			break
		}
		select {
		case code := <-done:
			t.Fatalf("stopped (exit %d) before listening:\n%s", code, logs.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("not listening within 30 s:\n%s", logs.String())
		}
	}
	return addr, logs, func() int {
		sigs <- os.Interrupt
		select {
		case c := <-done:
			return c
		case <-time.After(time.Minute):
			t.Fatalf("did not stop:\n%s", logs.String())
			return -1
		}
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

// A database whose configuration tables a newer version migrated (their
// ledger one higher than this build knows): the scheduler does not come up
// healthy with an empty configuration. It stays up, /health answers 503
// with the reason, every other route answers 503, and it loads nothing.
// Stopping it is clean. (Bench tables ahead alone switch off only the
// benchmarks: bench_newer_test.go.)
func TestNewerDatabaseIsUnhealthyNotEmpty(t *testing.T) {
	data := importSeed(t)
	db := openDB(t, data)
	var have int
	db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM cfg_migrations`).Scan(&have)
	if _, err := db.Exec(`INSERT INTO cfg_migrations (version, applied_at) VALUES (?, 0)`, have+1); err != nil {
		t.Fatal(err)
	}
	db.Close()

	addr, logs, stop := startOn(t, data)
	code, body := get(t, "http://"+addr+"/health")
	want := "the configuration tables are at version " + itoa(have+1) + " but this build knows " + itoa(have)
	if code != 503 || !strings.Contains(body, want) {
		t.Fatalf("/health %d %q, want 503 with %q", code, body, want)
	}
	for _, p := range []string{"/api/config", "/api/profiles", "/v1/models", "/api/system", "/api/bench/state"} {
		if code, body := get(t, "http://"+addr+p); code != 503 || !strings.Contains(body, want) {
			t.Fatalf("%s %d %q", p, code, body)
		}
	}
	r, err := http.Post("http://"+addr+"/api/config/profiles", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 503 {
		t.Fatalf("a write answered %d", r.StatusCode)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), want) {
		t.Fatalf("the reason is not logged:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "llm-scheduler started") || strings.Contains(logs.String(), "built-in defaults") {
		t.Fatalf("started anyway:\n%s", logs.String())
	}
	if c := stop(); c != 1 {
		t.Fatalf("exit %d, want 1 (it never served)", c)
	}
	// the ledger is left as it was
	db = openDB(t, data)
	defer db.Close()
	var now int
	db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM cfg_migrations`).Scan(&now)
	if now != have+1 {
		t.Fatalf("cfg_migrations at %d, was %d", now, have+1)
	}
}

// A database that cannot be opened for another reason (here: the file is
// not a database) is unhealthy the same way, with its reason.
func TestUnreadableDatabaseIsUnhealthy(t *testing.T) {
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, bench.DBFile), []byte("this is not a database, it is plain text and long enough to be read"), 0o644); err != nil {
		t.Fatal(err)
	}
	addr, _, stop := startOn(t, data)
	code, body := get(t, "http://"+addr+"/health")
	if code != 503 || !strings.Contains(body, "the database cannot be opened") {
		t.Fatalf("/health %d %q", code, body)
	}
	stop()
}

// No database file yet (first start): it starts, healthy, unconfigured.
func TestFirstStartIsHealthy(t *testing.T) {
	addr, logs, stop := startOn(t, filepath.Join(t.TempDir(), "data"))
	for !strings.Contains(logs.String(), "llm-scheduler started") {
		time.Sleep(20 * time.Millisecond)
	}
	if code, body := get(t, "http://"+addr+"/health"); code != 200 {
		t.Fatalf("/health %d %q", code, body)
	}
	if c := stop(); c != 0 {
		t.Fatalf("exit %d", c)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// The readiness round trip for a document: a newer version stored a profile
// field this version does not know. This version starts healthy with every
// profile (not revision 0 and no profiles), warns once, and GET /api/system
// shows the field.
func TestStoredFieldFromANewerVersionKeepsTheConfiguration(t *testing.T) {
	dir := t.TempDir()
	data, models := filepath.Join(dir, "data"), filepath.Join(dir, "models")
	os.MkdirAll(models, 0o755)
	file := filepath.Join(dir, "seed.yaml")
	os.WriteFile(file, []byte(seedYAML), 0o644)
	var out, errb strings.Builder
	if code := realMain([]string{"import-config", "--data-dir", data, "--models-dir", models, "--no-model-check", file}, &out, &errb); code != 0 {
		t.Fatalf("import: %d %s", code, errb.String())
	}
	db, err := sql.Open("sqlite", filepath.Join(data, bench.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`UPDATE config_revisions SET doc = replace(replace(doc, '"needs_mib":3001', '"needs_mib":3001,"x_field_from_the_future":"from a newer version"'), '"settings":{', '"x_top_from_the_future":{"a":1},"settings":{"x_setting_from_the_future":true,')`)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("edit: %v %d", err, n)
	}
	db.Close()

	addr, logs, stop := startOn(t, data)
	for !strings.Contains(logs.String(), "llm-scheduler started") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "profiles=2") || strings.Count(logs.String(), "field=profiles.*.x_field_from_the_future") != 1 || strings.Count(logs.String(), "field=settings.x_setting_from_the_future") != 1 || strings.Count(logs.String(), "field=x_top_from_the_future") != 1 {
		t.Fatalf("not started with both profiles and one warning:\n%s", logs.String())
	}
	if code, _ := get(t, "http://"+addr+"/health"); code != 200 {
		t.Fatalf("/health %d", code)
	}
	if code, body := get(t, "http://"+addr+"/api/system"); code != 200 || !strings.Contains(body, `"unknown_fields":["profiles.*.x_field_from_the_future","settings.x_setting_from_the_future","x_top_from_the_future"]`) {
		t.Fatalf("/api/system %d %s", code, body)
	}
	stop()
}

// A stored configuration of an older version that has retired settings starts
// as it is without them, and says so in one line.
func TestRetiredStoredSettingsWarnOnceAtStart(t *testing.T) {
	dir := t.TempDir()
	data, models := filepath.Join(dir, "data"), filepath.Join(dir, "models")
	os.MkdirAll(models, 0o755)
	file := filepath.Join(dir, "seed.yaml")
	os.WriteFile(file, []byte(seedYAML), 0o644)
	var out, errb strings.Builder
	if code := realMain([]string{"import-config", "--data-dir", data, "--models-dir", models, "--no-model-check", file}, &out, &errb); code != 0 {
		t.Fatalf("import: %d %s", code, errb.String())
	}
	db, err := sql.Open("sqlite", filepath.Join(data, bench.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`UPDATE config_revisions SET doc = replace(doc, '"settings":{', '"settings":{"server_bin":"/no/such/program","cache_ram_mib":512,')`)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("edit: %v %d", err, n)
	}
	db.Close()

	addr, logs, stop := startOn(t, data)
	waitLog(t, logs, "llm-scheduler started")
	if !strings.Contains(logs.String(), "profiles=2") || strings.Count(logs.String(), `settings="cache_ram_mib, server_bin"`) != 1 || strings.Count(logs.String(), "server_bin") != 1 {
		t.Fatalf("not started with both profiles and one warning:\n%s", logs.String())
	}
	if code, _ := get(t, "http://"+addr+"/health"); code != 200 {
		t.Fatalf("/health %d", code)
	}
	if code, body := get(t, "http://"+addr+"/api/system"); code != 200 || strings.Contains(body, "server_bin") {
		t.Fatalf("/api/system %d %s", code, body)
	}
	stop()
}

// A store with everything an older version could save and this one no longer
// writes starts: one warning for the retired settings, and all of it is read
// back.
func TestStoreWithAllOldDataStartsAndReads(t *testing.T) {
	data := importSeed(t)
	store, err := bench.OpenStore(data)
	if err != nil {
		t.Fatal(err)
	}
	saveBench := func(js string) {
		b, err := benchspec.ParseBenchmarkJSON([]byte(js))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveBenchmark(b, bench.SourceAPI, 1); err != nil {
			t.Fatal(err)
		}
	}
	saveBench(`{"id":"cold","name":"Cold","profile":"qwen","phases":[{"type":"load","cold":true},{"type":"unload"}]}`)
	saveBench(`{"id":"made","name":"Made","inputs":{"ctx":8192},"requests":[{"prompt":"hi"}]}`)
	su, err := benchspec.ParseSuiteJSON([]byte(`{"id":"mix","name":"Mix","benchmarks":[{"benchmark":"made","inputs":{"model":"a.gguf"}},{"benchmark":"cold","matrix":{"ctx":[1024,2048]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSuite(su, bench.SourceAPI, 1); err != nil {
		t.Fatal(err)
	}
	run := &bench.Run{ID: "run-old", Kind: bench.RunKindBenchmark, BenchmarkID: "cold", SuiteName: "Cold", State: bench.RunCompleted, QueuedAt: 1, StartedAt: 2, FinishedAt: 3}
	if err := store.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	load := &bench.LoadResult{LoadS: 12.5, LoadMode: bench.LoadModePushed}
	st := &bench.Step{RunID: run.ID, BenchmarkID: "cold", Name: "Cold", Profile: "qwen", State: bench.StepDone, Outcome: bench.OutcomeReady, Load: load}
	if err := store.AddStep(st); err != nil {
		t.Fatal(err)
	}
	ph := &bench.PhaseResult{StepID: st.ID, RunID: run.ID, Type: benchspec.PhaseLoad, State: bench.PhaseDone, Outcome: bench.PhaseOK,
		Load: load, Cold: &bench.ColdResult{Requested: true, Verified: true}}
	if err := store.AddPhase(ph); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(data, bench.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`UPDATE config_revisions SET doc = replace(replace(doc, '"settings":{', '"settings":{"max_pool":3,"worker_model_dir":true,'), '"qwen":{', '"qwen":{"build":"b1","files":["a.gguf"],')`)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("edit: %v %d", err, n)
	}
	var doc string
	if err := db.QueryRow(`SELECT doc FROM config_revisions`).Scan(&doc); err != nil || !strings.Contains(doc, `"max_pool"`) || !strings.Contains(doc, `"build":"b1"`) {
		t.Fatalf("the stored document was not edited: %v %s", err, doc)
	}
	db.Close()

	addr, logs, stop := startOn(t, data)
	defer stop()
	waitLog(t, logs, "llm-scheduler started")
	if !strings.Contains(logs.String(), "profiles=2") || strings.Count(logs.String(), `settings="max_pool, worker_model_dir"`) != 1 || strings.Contains(logs.String(), "unknown_fields") {
		t.Fatalf("not started with both profiles and one warning:\n%s", logs.String())
	}
	read := func(path string, want ...string) string {
		t.Helper()
		code, body := get(t, "http://"+addr+path)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s lacks %q: %s", path, w, body)
			}
		}
		return body
	}
	read("/api/bench/benchmarks/cold", `"cold":true`)
	read("/api/bench/benchmarks/made", `"inputs":{"ctx":8192}`)
	read("/api/bench/suites/mix", `"made"`, `"model":"a.gguf"`, `"matrix":{"ctx":[1024,2048]}`)
	read("/api/bench/runs/run-old", `"load_mode":"pushed"`, `"cold":{"requested":true,"verified":true`)
	for _, path := range []string{"/api/config/settings", "/api/config/profiles/qwen"} {
		if body := read(path); strings.Contains(body, "max_pool") || strings.Contains(body, "worker_model_dir") || strings.Contains(body, `"build"`) || strings.Contains(body, `"files"`) {
			t.Errorf("%s serves a retired key: %s", path, body)
		}
	}
	read("/api/system")
}

// A stored configuration this version finds invalid is not replaced by an
// empty one either: unhealthy, with the reason.
func TestInvalidStoredConfigurationIsUnhealthy(t *testing.T) {
	dir := t.TempDir()
	data, models := filepath.Join(dir, "data"), filepath.Join(dir, "models")
	os.MkdirAll(models, 0o755)
	file := filepath.Join(dir, "seed.yaml")
	os.WriteFile(file, []byte("listen: \"127.0.0.1:0\"\nprofiles:\n  qwen: {kind: command, cmd: \"engine --port ${PORT}\", needs_mib: 3000}\n"), 0o644)
	var out, errb strings.Builder
	if code := realMain([]string{"import-config", "--data-dir", data, "--models-dir", models, "--no-model-check", file}, &out, &errb); code != 0 {
		t.Fatalf("import: %d %s", code, errb.String())
	}
	db, _ := sql.Open("sqlite", filepath.Join(data, bench.DBFile))
	if _, err := db.Exec(`UPDATE config_revisions SET doc = replace(doc, '"needs_mib":3000', '"needs_mib":-1')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	addr, _, stop := startOn(t, data)
	if code, body := get(t, "http://"+addr+"/health"); code != 503 || !strings.Contains(body, "is invalid") {
		t.Fatalf("/health %d %q", code, body)
	}
	stop()
}

// waitLog waits until the scheduler's log holds text, for at most a minute.
// On a timeout it fails the test and prints the log.
func waitLog(t *testing.T, logs *syncBuf, text string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(logs.String(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q within a minute:\n%s", text, logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
