package enginestore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ProgramPath is a verified program file of a platform on disk and its
// platform folder (a script role on the scheduler's machine, R4): the
// same checks as Open, nothing copied.
func TestProgramPath(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	file, dir, err := d.ProgramPath(ref, "linux-x86_64-cuda", "bin/helper")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "bin", "helper")
	if file != want || dir != filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda") {
		t.Fatalf("file %s dir %s", file, dir)
	}
	if _, _, err := d.ProgramPath(ref, "windows-arm64", "bin/helper"); !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("unknown platform: %v", err)
	}
	for _, p := range []string{"nope", "../engine.json", "/bin/helper"} {
		if _, _, err := d.ProgramPath(ref, "linux-x86_64-cuda", p); !errors.Is(err, ErrNoFile) {
			t.Errorf("path %q: %v", p, err)
		}
	}
	if _, _, err := d.ProgramPath(Ref{"alpha", "zzz"}, "linux-x86_64-cuda", "bin/helper"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown build: %v", err)
	}
	os.WriteFile(want, []byte("xx"), 0o644)
	later := time.Now().Add(2 * time.Second)
	os.Chtimes(want, later, later)
	if _, _, err := d.ProgramPath(ref, "linux-x86_64-cuda", "bin/helper"); !errors.Is(err, ErrVerify) {
		t.Fatalf("a changed file was given: %v", err)
	}
}
