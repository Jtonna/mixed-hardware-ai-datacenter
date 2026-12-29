package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/usage"
)

// The data folder as a role on the scheduler's machine (another uid) sees
// it (hardening S2). dir mode bits for others: x only, so it can pass
// through to its build but list and read nothing; every file: nothing for
// group or others. The build folders are the store's own (0700, shared
// with the roles' group only while a role runs) and are not checked here.
func privateTree(t *testing.T, root string, buildDirs map[string]bool) {
	t.Helper()
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Errorf("%s: %v", p, err)
			return nil
		}
		if buildDirs[p] {
			return filepath.SkipDir
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		m := fi.Mode().Perm()
		switch {
		case d.IsDir() && m&0o066 != 0:
			t.Errorf("folder %s is %04o: others or the group may list or write it", p, m)
		case !d.IsDir() && m&0o077 != 0:
			t.Errorf("file %s is %04o: the group or others may read it", p, m)
		}
		return nil
	})
}

// A fresh data folder after import-config, an engine import with an
// active build and labels, a start and a stop: the folder is 0711, the
// databases and their -wal and -shm files 0600, and nothing else in it is
// open to others.
func TestDataDir_PrivateFromTheStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	// engines under the data folder (the default), imported before the start
	src := filepath.Join(dir, "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1", Platforms: map[string]map[string][]byte{"linux-x86_64": {"server": []byte("x")}},
		Lib: map[string][]byte{"toy.star": []byte("x = 1\n")}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(filepath.Join(data, "engines"))
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	ref := enginestore.Ref{Engine: "toy", Build: "b1"}
	if err := st.SetActive(ref); err != nil {
		t.Fatal(err)
	}
	note := "kept"
	if _, _, err := st.EditLabels(ref, enginestore.LabelEdit{Note: &note}); err != nil {
		t.Fatal(err)
	}
	startLogIn(t, dir, "listen: \"127.0.0.1:0\"\nlocal_node: host-1\ndefaults: {membership: agents}\nprofiles: {}\n", "")
	fi, err := os.Stat(data)
	if err != nil || fi.Mode().Perm() != 0o711 {
		t.Fatalf("data folder %v %v, want 0711", fi.Mode().Perm(), err)
	}
	for _, n := range []string{"scheduler.db", "usage.db"} {
		fi, err := os.Stat(filepath.Join(data, n))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v, want 0600", n, fi.Mode().Perm(), err)
		}
	}
	privateTree(t, data, map[string]bool{filepath.Join(data, "engines", "toy", "b1"): true})
}

// Files an older release left open (0644 databases with their -wal and
// -shm, a 0755 folder, bench transcripts, engine store folders) are
// tightened at start, logged once, and a second start changes nothing.
func TestTightenDataDir_MigratesExisting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	data := t.TempDir()
	os.Chmod(data, 0o755)
	eng := filepath.Join(data, "engines")
	for _, d := range []string{"bench-runs/r1", "engines/toy/b1", "engines/.labels/toy", "engines/.verified/toy", "local-launch"} {
		os.MkdirAll(filepath.Join(data, d), 0o755)
	}
	os.Chmod(filepath.Join(data, "engines", "toy", "b1"), 0o700) // a build folder: the store's own
	os.Chmod(filepath.Join(data, "local-launch"), 0o711)
	for _, f := range []string{"scheduler.db", "scheduler.db-wal", "scheduler.db-shm", "usage.db", "usage.db-wal", "usage.db-shm",
		"bench-runs/r1/step-001.json", "engines/.active.json", "engines/.labels/toy/b1.json", "engines/.verified/toy/b1.json"} {
		os.WriteFile(filepath.Join(data, f), []byte("x"), 0o644)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if why := tightenDataDir(data, eng, log, os.Chmod); why != "" {
		t.Fatalf("problem %q", why)
	}
	privateTree(t, data, map[string]bool{filepath.Join(data, "engines", "toy", "b1"): true})
	if fi, _ := os.Stat(filepath.Join(data, "engines", "toy", "b1")); fi.Mode().Perm() != 0o700 {
		t.Fatalf("the build folder was changed: %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(data, "local-launch")); fi.Mode().Perm() != 0o711 {
		t.Fatalf("the key folder was changed: %v", fi.Mode().Perm())
	}
	if n := strings.Count(logs.String(), "data folder made private"); n != 1 || !strings.Contains(logs.String(), "scheduler.db-wal") {
		t.Fatalf("want one INFO line naming the files, got %d:\n%s", n, logs.String())
	}
	logs.Reset()
	if why := tightenDataDir(data, eng, log, os.Chmod); why != "" || logs.Len() != 0 {
		t.Fatalf("second start: %q, logged %q", why, logs.String())
	}
}

// A file that cannot be tightened is an ERROR naming it, and local launches
// are then off with that reason; the scheduler itself goes on.
func TestTightenDataDir_FailureTurnsLocalLaunchesOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	data := t.TempDir()
	os.WriteFile(filepath.Join(data, "usage.db"), []byte("x"), 0o644)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	chmod := func(p string, m fs.FileMode) error {
		if filepath.Base(p) == "usage.db" {
			return errors.New("read-only file system")
		}
		return os.Chmod(p, m)
	}
	why := tightenDataDir(data, filepath.Join(data, "engines"), log, chmod)
	if !strings.Contains(why, filepath.Join(data, "usage.db")) || !strings.Contains(why, "read-only file system") {
		t.Fatalf("problem %q", why)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "usage.db") {
		t.Fatalf("no ERROR naming the file:\n%s", logs.String())
	}
	t.Setenv(scheduler.EnvLocalEngines, "toy/b1@sha256:"+strings.Repeat("ab", 32))
	logs.Reset()
	l := localLaunch(nil, enginestore.Open(t.TempDir()), t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, log, dataDirOffWords(why))
	if s := l.Status(); s.On || !strings.Contains(s.Off, "the data folder could not be made private") || !strings.Contains(s.Off, "usage.db") {
		t.Fatalf("local launches: on %v off %q", s.On, s.Off)
	}
	if strings.Contains(logs.String(), "may run") || strings.Count(logs.String(), "local launches are off") != 1 {
		t.Fatalf("the start log says on, or off more than once:\n%s", logs.String())
	}
	if dataDirOffWords("") != "" {
		t.Fatal("no problem: an off reason")
	}
}

// At start, a data file that cannot be made private leaves the scheduler
// running and turns local launches off, logged.
func TestDataDir_FailureAtStartTurnsLocalLaunchesOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	defer func(c func(string, fs.FileMode) error) { dataChmod = c }(dataChmod)
	dataChmod = func(p string, m fs.FileMode) error {
		if filepath.Base(p) == "scheduler.db" {
			return errors.New("operation not permitted")
		}
		return os.Chmod(p, m)
	}
	t.Setenv(scheduler.EnvLocalEngines, "toy/b1@sha256:"+strings.Repeat("ab", 32)) // launches are off anyway without an allowlist
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "data"), 0o755)
	os.WriteFile(filepath.Join(dir, "data", "scheduler.db"), nil, 0o644) // as an older release left it
	out := startLogIn(t, dir, "listen: \"127.0.0.1:0\"\nlocal_node: host-1\ndefaults: {membership: agents}\nprofiles: {}\n", "")
	if !strings.Contains(out, `level=ERROR msg="local launches are off: the data folder could not be made private (`) || !strings.Contains(out, "scheduler.db: operation not permitted") {
		t.Fatalf("no ERROR turning local launches off:\n%s", out)
	}
	if !strings.Contains(out, "msg=stopped") {
		t.Fatalf("the scheduler did not run and stop cleanly:\n%s", out)
	}
}

// startLogIn is startLog with its folders under dir (data, models), so a
// test can prepare the data folder first.
func startLogIn(t *testing.T, dir, yaml, want string) string {
	t.Helper()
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

// The stores create their databases private, with no start-up migration
// to help: while open, scheduler.db and usage.db and their -wal and -shm
// files are 0600, in a folder made 0711.
func TestStores_CreateDatabasesPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	data := filepath.Join(t.TempDir(), "data")
	b, err := bench.OpenShared(data)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	u := usage.Open(usage.Options{Dir: data, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	defer u.Close()
	if fi, err := os.Stat(data); err != nil || fi.Mode().Perm() != 0o711 {
		t.Fatalf("data folder %v %v, want 0711", fi.Mode().Perm(), err)
	}
	for _, n := range []string{"scheduler.db", "scheduler.db-wal", "scheduler.db-shm", "usage.db", "usage.db-wal", "usage.db-shm"} {
		fi, err := os.Stat(filepath.Join(data, n))
		if err != nil {
			t.Errorf("%s: %v", n, err)
			continue
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s is %04o, want 0600", n, fi.Mode().Perm())
		}
	}
}

// A clean stop ends local launches (hardening S3): the roles' user is
// reaped after the children have stopped, and that is logged.
func TestCleanStopStopsLocalRoles(t *testing.T) {
	out := startLog(t, "listen: \"127.0.0.1:0\"\nlocal_node: host-1\ndefaults: {membership: agents}\nprofiles: {}\n", "")
	if !strings.Contains(out, "local roles stopped: no process of the roles' user is left") {
		t.Fatalf("no reap of the roles' user at the stop:\n%s", out)
	}
	if strings.Index(out, "local roles stopped") > strings.Index(out, "msg=stopped") {
		t.Fatalf("reaped after the stop line:\n%s", out)
	}
}
