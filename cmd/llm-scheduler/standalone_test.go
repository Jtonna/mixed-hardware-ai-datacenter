package main

import (
	"bytes"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// syncBuf is a log sink that the scheduler's goroutines and the test share.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// startLog imports yaml into a fresh database, starts the scheduler, waits
// until want has been logged (or the scheduler has started, when want is
// empty), stops it and returns everything it logged.
func startLog(t *testing.T, yaml, want string) string {
	t.Helper()
	// Test names stay clear of the word fleet: the temporary folders carry them into the log.
	dir := t.TempDir()
	file := filepath.Join(dir, "seed.yaml")
	if err := os.WriteFile(file, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	data, models := filepath.Join(dir, "data"), filepath.Join(dir, "models")
	if err := os.MkdirAll(models, 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := realMain([]string{"import-config", "--data-dir", data, "--models-dir", models, file}, &out, &errb); code != 0 {
		t.Fatalf("import: exit %d: %s", code, errb.String())
	}
	return startStored(t, dir, want)
}

// startStored is startLog on the database already in dir/data, with nothing
// imported.
func startStored(t *testing.T, dir, want string) string {
	t.Helper()
	data, models := filepath.Join(dir, "data"), filepath.Join(dir, "models")
	if want == "" {
		want = "llm-scheduler started"
	}
	var logs syncBuf
	sigs := make(chan os.Signal, 2)
	done := make(chan int, 1)
	boot := config.Bootstrap{Listen: "127.0.0.1:0", DataDir: data, ModelsDir: models}
	go func() {
		done <- serveUntil(boot, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), sigs)
	}()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(logs.String(), want) {
		select {
		case code := <-done:
			t.Fatalf("the scheduler stopped (exit %d) before logging %q:\n%s", code, want, logs.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q within a minute:\n%s", want, logs.String())
		}
	}
	sigs <- os.Interrupt
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		t.Fatalf("the scheduler did not stop:\n%s", logs.String())
	}
	return logs.String()
}

// The scheduler stands alone: a stored configuration without a section of an
// older version starts with no log line at any level that names one, and one
// INFO line says where the nodes come from. One with such a section starts the
// same and says so in exactly one line, the warning.
func TestAgentsStartStandsAlone(t *testing.T) {
	const yaml = "listen: \"127.0.0.1:0\"\nlocal_node: host-1\ndefaults: {membership: agents}\nprofiles: {}\n"
	for name, section := range map[string]string{
		"no section": "",
		"empty":      `, "fleet": {}, "recovery": {}, "node_overrides": {}`,
		"url set":    `, "fleet": {"url": "http://192.0.2.1:8090", "stale_after": "30s"}`,
		"wrong type": `, "fleet": 5`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			startLogIn(t, dir, yaml, "")
			if section != "" {
				storeRaw(t, filepath.Join(dir, "data"), `{"settings": {"local_node": "host-1"}, "profiles": {}`+section+`}`)
			}
			out := startStored(t, dir, "")
			t.Logf("start log:\n%s", out)
			var named []string
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(strings.ToLower(line), "fleet") {
					named = append(named, line)
				}
			}
			switch {
			case name == "no section" || name == "empty":
				if len(named) != 0 {
					t.Errorf("log lines name the fleet: %q", named)
				}
			case len(named) != 1 || !strings.Contains(named[0], "level=WARN") || !strings.Contains(named[0], "not used any more"):
				t.Errorf("want one warning that names the section, got %q", named)
			}
			if !strings.Contains(out, `level=INFO msg="membership is agents: nodes come from potluck-agent registrations"`) {
				t.Errorf("no INFO line on where the nodes come from:\n%s", out)
			}
			if !strings.Contains(out, "msg=stopped") {
				t.Errorf("no clean stop:\n%s", out)
			}
		})
	}
}

// storeRaw writes doc as the next configuration revision, as a scheduler of
// another version would have left it.
func storeRaw(t *testing.T, dataDir, doc string) {
	t.Helper()
	db, err := bench.OpenShared(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO config_revisions (revision, ts, source, actor, doc)
			SELECT MAX(revision)+1, 0, 'test', 'test', ? FROM config_revisions`, doc)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
