package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

func writeConfig(t *testing.T, models, profiles string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	y := "listen: \"127.0.0.1:0\"\nmodels_dir: " + filepath.ToSlash(models) + "\nlocal_node: host-1\ndefaults: {membership: agents}\ntiers:\n  - match: {local: true}\n    priority: 1\nprofiles:\n" + profiles
	if err := os.WriteFile(p, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// commandA is the profile a, a command that needs mib.
func commandA(mib int) string {
	return fmt.Sprintf("  a:\n    kind: command\n    cmd: \"engine --port ${PORT}\"\n    needs_mib: %d\n", mib)
}

func TestVersionFlag(t *testing.T) {
	var out, errb bytes.Buffer
	if code := realMain([]string{"--version"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.HasPrefix(out.String(), "llm-scheduler ") {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestImportConfigCheckAndRefuse(t *testing.T) {
	models := t.TempDir()
	good := writeConfig(t, models, commandA(100))
	var out, errb bytes.Buffer
	if code := realMain([]string{"import-config", "--check", good}, &out, &errb); code != 0 {
		t.Fatalf("good config: exit %d: %s", code, errb.String())
	}
	bad := writeConfig(t, models, strings.Replace(commandA(100), "${PORT}", "8080", 1))
	out.Reset()
	errb.Reset()
	if code := realMain([]string{"import-config", "--check", bad}, &out, &errb); code != 1 {
		t.Fatalf("bad config: exit %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "must contain ${PORT}") {
		t.Fatalf("errors not printed: %q", errb.String())
	}
	if code := realMain([]string{"import-config", "--check", filepath.Join(models, "nope.yaml")}, &out, &errb); code != 1 {
		t.Fatalf("missing file: exit %d", code)
	}
}

func TestImportConfigWritesRevisionOneAndRefusesSecond(t *testing.T) {
	models := t.TempDir()
	file := writeConfig(t, models, commandA(100))
	data := t.TempDir()
	var out, errb bytes.Buffer
	args := []string{"import-config", "--data-dir", data, "--models-dir", models, file}
	if code := realMain(args, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "revision 1") {
		t.Fatalf("stdout %q", out.String())
	}
	out.Reset()
	errb.Reset()
	if code := realMain(args, &out, &errb); code != 1 || !strings.Contains(errb.String(), "--replace") {
		t.Fatalf("second import: exit %d %q", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	file2 := writeConfig(t, models, commandA(200))
	if code := realMain([]string{"import-config", "--replace", "--data-dir", data, "--models-dir", models, file2}, &out, &errb); code != 0 || !strings.Contains(out.String(), "revision 2") {
		t.Fatalf("replace: exit %d %q %q", code, out.String(), errb.String())
	}
}

// The start configuration of local_probe_cmd: unset is the built-in command,
// set but empty is no probe (unlike the other variables), a flag wins.
func TestLocalProbeCmdOfTheStartConfiguration(t *testing.T) {
	read := func(args ...string) string {
		t.Helper()
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		bf := bindBootstrap(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		c, err := config.Build(config.NewDocument(), bf.value(), config.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return c.LocalProbeCmd
	}
	t.Setenv(envLocalProbeCmd, "") // restored after the test
	os.Unsetenv(envLocalProbeCmd)
	if got := read(); got != config.DefaultLocalProbeCmd {
		t.Errorf("unset: %q", got)
	}
	if got := read("--local-probe-cmd", "a b"); got != "a b" {
		t.Errorf("the flag: %q", got)
	}
	t.Setenv(envLocalProbeCmd, "")
	if got := read(); got != "" {
		t.Errorf("set but empty: %q", got)
	}
	t.Setenv(envLocalProbeCmd, " c d ")
	if got := read(); got != "c d" {
		t.Errorf("set: %q", got)
	}
	if got := read("--local-probe-cmd="); got != "" {
		t.Errorf("an empty flag over the variable: %q", got)
	}
}

// The file's value of a setting that only the start configuration sets is
// named and left out; the rest of the file is imported.
func TestImportConfigLeavesStartOnlySettingsOut(t *testing.T) {
	models, data := t.TempDir(), t.TempDir()
	file := writeConfig(t, models, commandA(100)+"local_probe_cmd: other-probe\n")
	var out, errb bytes.Buffer
	if code := realMain([]string{"import-config", "--data-dir", data, "--models-dir", models, file}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if strings.Count(out.String(), "value of local_probe_cmd is not used") != 1 || strings.Contains(out.String(), "server_bin") || !strings.Contains(out.String(), "revision 1") {
		t.Errorf("stdout %q", out.String())
	}
	st, err := bench.OpenStore(data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var doc string
	if err := st.DB().QueryRow(`SELECT doc FROM config_revisions`).Scan(&doc); err != nil || strings.Contains(doc, "other-probe") {
		t.Errorf("stored: %s %v", doc, err)
	}
}

// storeOlder puts a profile an older version stored into the newest revision
// of the database in data, as raw JSON: this version writes none.
func storeOlder(t *testing.T, data, id, raw string) {
	t.Helper()
	st, err := bench.OpenStore(data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE config_revisions SET doc = json_set(doc, '$.profiles.' || ?, json(?)) WHERE revision = (SELECT MAX(revision) FROM config_revisions)`, id, raw)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// import-config --check answers as the import would, also for a file that
// carries a stored profile this version does not run; it writes nothing.
func TestImportConfigCheckAgreesWithTheImport(t *testing.T) {
	models := t.TempDir()
	os.WriteFile(filepath.Join(models, "a.gguf"), []byte("x"), 0o644)
	const added = "  c:\n    kind: command\n    cmd: serve ${PORT}\n    needs_mib: 100\n"
	kept := "  a:\n    model: a.gguf\n    ctx: 1024\n    needs_mib: 100\n    aliases: [b]\n"
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := realMain(append([]string{"import-config", "--models-dir", models}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	data, empty := t.TempDir(), t.TempDir()
	if code, out := run("--data-dir", data, writeConfig(t, models, "")); code != 0 {
		t.Fatalf("import: %d %s", code, out)
	}
	storeOlder(t, data, "a", `{"model":"a.gguf","ctx":1024,"needs_mib":100,"aliases":["b"]}`)
	for _, c := range []struct {
		name, data, profiles string
		want                 int
	}{
		{"unchanged beside a new one", data, kept + added, 0},
		{"changed", data, strings.Replace(kept, "1024", "2048", 1) + added, 1},
		{"another name", data, strings.Replace(kept, "  a:", "  z:", 1), 1},
		{"nothing stored", empty, kept + added, 1},
	} {
		file := writeConfig(t, models, c.profiles)
		files := func() string {
			var s []string
			l, _ := os.ReadDir(c.data)
			for _, f := range l {
				s = append(s, f.Name())
			}
			return strings.Join(s, " ")
		}
		before := files()
		check, out := run("--check", "--data-dir", c.data, file)
		if after := files(); after != before {
			t.Errorf("%s: the check left %q, there was %q", c.name, after, before)
		}
		if check != c.want || c.want == 1 && !strings.Contains(out, "It is kept as stored") {
			t.Errorf("%s: check %d, want %d: %s", c.name, check, c.want, out)
		}
		if imported, out := run("--replace", "--data-dir", c.data, file); imported != check {
			t.Errorf("%s: import %d, check %d: %s", c.name, imported, check, out)
		}
	}
}

func TestUnknownFlagIsUsageError(t *testing.T) {
	var out, errb bytes.Buffer
	if code := realMain([]string{"--bogus"}, &out, &errb); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}

// A shutdown that overran its grace (children were killed) is not a clean
// stop: exit non-zero and say why.
func TestExitCodeAfterShutdown(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if got := exitCodeAfterShutdown(0, nil, log); got != 0 {
		t.Fatalf("clean shutdown: exit %d", got)
	}
	if got := exitCodeAfterShutdown(1, nil, log); got != 1 {
		t.Fatalf("earlier failure must stay: exit %d", got)
	}
	if buf.Len() != 0 {
		t.Fatalf("clean shutdown logged: %s", buf.String())
	}
	if got := exitCodeAfterShutdown(0, context.DeadlineExceeded, log); got != 1 {
		t.Fatalf("overrun shutdown: exit %d, want 1", got)
	}
	if out := buf.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "killed") {
		t.Fatalf("no explanation logged: %q", out)
	}
}

func TestHistoryStartedAndStoppingEvents(t *testing.T) {
	cfg, err := config.Load(writeConfig(t, t.TempDir(), commandA(100)))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	e := startedEvent(cfg, "9.9.9", now)
	if e.Type != "schedulerStarted" || e.Data["version"] != "9.9.9" || e.Data["profiles"] != 1 || !strings.Contains(e.Summary, "9.9.9") {
		t.Fatalf("%+v", e)
	}
	safety := e.Data["safety"].(map[string]any)
	if _, old := safety["recovery_enabled"]; old || safety["load_memory_floor_mib"] != 768 {
		t.Fatalf("safety %+v", safety)
	}
	if _, err := json.Marshal(e); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(e)
	t.Logf("%s", b)
	s := stoppingEvent("terminated", now)
	if s.Type != "schedulerStopping" || s.Data["reason"] != "terminated" {
		t.Fatalf("%+v", s)
	}
	b, _ = json.Marshal(s)
	t.Logf("%s", b)
	// Written through a store, they survive a restart.
	dir := t.TempDir()
	st := history.Open(history.Options{Dir: dir})
	st.Record(e)
	st.Record(s)
	st.Close()
	st = history.Open(history.Options{Dir: dir})
	defer st.Close()
	if r := st.Query(history.Query{Asc: true}); len(r.Events) != 2 || r.Events[0].Type != "schedulerStarted" {
		t.Fatalf("%+v", r)
	}
}
