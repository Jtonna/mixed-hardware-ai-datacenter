package modelsrc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The models folder holds Potluck's .trash/<id>/ (models slice 3) and other
// dot-folders (the owner's .incoming): the share probe never reads a file in
// them, nor a dot-file at the top. A folder with only those is "no model
// file"; with a model file too, the probe reads that one.
func TestProbeRead_SkipsDotFolders(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{".trash/0123456789ab/a.gguf", ".incoming/b.gguf", ".potluck-uploads/c.gguf"} {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
		os.WriteFile(filepath.Join(dir, p), []byte("GGUF"), 0o644)
	}
	os.WriteFile(filepath.Join(dir, ".hidden.gguf"), []byte("GGUF"), 0o644)
	if err := ProbeRead(dir); !errors.Is(err, ErrNoModelFile) {
		t.Fatalf("only dot-names: %v, want ErrNoModelFile", err)
	}
	os.WriteFile(filepath.Join(dir, "z.gguf"), []byte("GGUF"), 0o644)
	if err := ProbeRead(dir); err != nil {
		t.Fatalf("with a model file: %v", err)
	}
}

// A models folder whose models all sit in sub-folders (flux/, sd15/) is
// reachable: the probe reads a file found in them, never one in a dot-folder,
// and an empty tree of folders is still "no model file".
func TestProbeRead_SubFolders(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".trash", "x"), 0o755)
	os.WriteFile(filepath.Join(dir, ".trash", "x", "a.gguf"), []byte("GGUF"), 0o644)
	os.MkdirAll(filepath.Join(dir, "empty", "deeper"), 0o755)
	if err := ProbeRead(dir); !errors.Is(err, ErrNoModelFile) {
		t.Fatalf("only empty and dot folders: %v, want ErrNoModelFile", err)
	}
	os.MkdirAll(filepath.Join(dir, "sd15"), 0o755)
	os.WriteFile(filepath.Join(dir, "sd15", "m.gguf"), []byte("GGUF"), 0o644)
	if p, _ := probeFile(dir, 0); p != filepath.Join(dir, "sd15", "m.gguf") {
		t.Fatalf("probe file %q", p)
	}
	if err := ProbeRead(dir); err != nil {
		t.Fatalf("model in a sub-folder: %v", err)
	}
	deep := filepath.Join(dir, "a", "b", "c", "d")
	os.RemoveAll(filepath.Join(dir, "sd15"))
	os.MkdirAll(deep, 0o755)
	os.WriteFile(filepath.Join(deep, "m.gguf"), []byte("GGUF"), 0o644)
	if err := ProbeRead(dir); !errors.Is(err, ErrNoModelFile) {
		t.Fatalf("a file deeper than probeDepth: %v, want ErrNoModelFile", err)
	}
}
