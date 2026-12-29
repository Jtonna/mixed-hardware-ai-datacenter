//go:build !windows

package history

import (
	"os"
	"path/filepath"
	"testing"
)

// The history is the scheduler's alone (hardening review): its folder is
// created 0700 and each events file 0600.
func TestHistory_PrivateModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	s := Open(Options{Dir: dir, MaxFileBytes: 1 << 20, KeepFiles: 4})
	s.Record(Event{Ts: 1000, Type: "x", Severity: Info, Summary: "s"})
	s.Close()
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("history folder %v %v, want 0700", fi.Mode().Perm(), err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) == 0 {
		t.Fatal("no events file")
	}
	for _, e := range ents {
		fi, _ := e.Info()
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s %04o, want 0600", e.Name(), fi.Mode().Perm())
		}
	}
}
