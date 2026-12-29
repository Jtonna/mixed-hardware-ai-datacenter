//go:build !windows

package instance

import (
	"os"
	"path/filepath"
	"testing"
)

// A child's full log is the scheduler's alone (hardening review): a role on
// the scheduler's machine runs as another user and must not read other
// children's output. The folder is created 0700, each file 0600.
func TestChildLog_PrivateModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	l := &ProcessLauncher{LogDir: dir}
	if err := l.PrepareLogDir(); err != nil {
		t.Fatal(err)
	}
	f, err := l.createLogFile("p", 1)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("log folder %04o, want 0700", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(f.Name()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("log file %04o, want 0600", fi.Mode().Perm())
	}
}
