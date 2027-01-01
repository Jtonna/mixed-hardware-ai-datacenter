package modelsrc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A probe reads the file it read last again (no walk), looks only at the top
// folder for a while after a walk found nothing, and still counts models in
// sub-folders (the fix of 4c1acbf).
func TestProbeReadWithHintAndShallow(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "flux", "dev", "m.gguf")
	os.MkdirAll(filepath.Dir(deep), 0o755)
	os.WriteFile(deep, []byte("GGUF"), 0o644)
	got, err := ProbeReadWith(dir, "", false)
	if err != nil || got != deep {
		t.Fatal(got, err)
	}
	// A top-level file would win a walk; with the hint the same file is read.
	os.WriteFile(filepath.Join(dir, "a.gguf"), []byte("GGUF"), 0o644)
	if got, err := ProbeReadWith(dir, deep, false); err != nil || got != deep {
		t.Fatal("the hint is read without a walk:", got, err)
	}
	// A hint that is gone, outside dir, or under a dot-folder: a walk.
	for _, h := range []string{filepath.Join(dir, "gone.gguf"), filepath.Join(filepath.Dir(dir), "x"), filepath.Join(dir, ".cache", "m.gguf")} {
		if got, err := ProbeReadWith(dir, h, false); err != nil || got != filepath.Join(dir, "a.gguf") {
			t.Errorf("hint %s: %q %v", h, got, err)
		}
	}
	// Shallow: only the top folder.
	os.Remove(filepath.Join(dir, "a.gguf"))
	if _, err := ProbeReadWith(dir, "", true); !errors.Is(err, ErrNoModelFile) {
		t.Fatal("shallow walked:", err)
	}
	// An unreadable top folder fails even with a hint.
	if _, err := ProbeReadWith(filepath.Join(dir, "missing"), deep, false); err == nil {
		t.Fatal("missing folder")
	}
}

func TestExecProberCache(t *testing.T) {
	now := time.Unix(1000, 0)
	e := &ExecProber{Exe: "agent", Now: func() time.Time { return now }}
	if a := strings.Join(e.args("/m"), " "); a != "probe-read /m" {
		t.Fatal(a)
	}
	e.learn("/m", false, "/m/flux/a.gguf", nil)
	if a := strings.Join(e.args("/m"), " "); a != "probe-read /m --hint /m/flux/a.gguf" {
		t.Fatal(a)
	}
	// The folder emptied: a walk found nothing; the next minute is shallow.
	e.learn("/m", false, "", errors.New("exit status 1: "+ErrNoModelFile.Error()))
	if a := strings.Join(e.args("/m"), " "); a != "probe-read /m --shallow" {
		t.Fatal(a)
	}
	// A shallow probe that finds nothing does not push the walk further out.
	e.learn("/m", true, "", errors.New("exit status 1: "+ErrNoModelFile.Error()))
	now = now.Add(61 * time.Second)
	if a := strings.Join(e.args("/m"), " "); a != "probe-read /m" {
		t.Fatal("a full walk again after a minute:", a)
	}
	// Another error (a hung share) keeps the hint.
	e.learn("/m", false, "/m/b.gguf", nil)
	e.learn("/m", false, "", errors.New("signal: killed"))
	if a := strings.Join(e.args("/m"), " "); !strings.Contains(a, "--hint /m/b.gguf") {
		t.Fatal(a)
	}
}

// The probe reads the first top-level file in name order, with no preference
// for *.gguf: a.bin comes before b.gguf.
func TestProbeReadNameOrderNoGGUFPreference(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "b.gguf"), []byte("GGUF"), 0o644)
	os.WriteFile(filepath.Join(dir, "a.bin"), []byte("x"), 0o644)
	got, err := ProbeReadWith(dir, "", false)
	if err != nil || got != filepath.Join(dir, "a.bin") {
		t.Fatal(got, err)
	}
}
