package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A probe's {file:<rel>} resolves only to a regular file inside the models
// folder, after every symbolic link: a link out of the folder, a link to a
// folder, a folder and a missing file are refused; a link that stays
// inside resolves to its target; the models folder may itself be a link.
func TestModelFile_SymlinksStayInside(t *testing.T) {
	base := t.TempDir()
	models := filepath.Join(base, "models")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(models, "sub"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(models, "sub", "a.gguf"))
	write(filepath.Join(outside, "secret"))
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(models, "out.gguf")); err != nil {
		t.Skipf("symbolic links are not available here: %v", err)
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink(filepath.Join("sub", "a.gguf"), filepath.Join(models, "in.gguf")))
	must(os.Symlink(outside, filepath.Join(models, "outdir")))
	must(os.Symlink(filepath.Join(models, "sub"), filepath.Join(models, "subdir")))
	must(os.Symlink(models, filepath.Join(base, "modelslink")))

	realA, _ := filepath.EvalSymlinks(filepath.Join(models, "sub", "a.gguf"))
	for _, tc := range []struct {
		root, rel string
		want      string // "" refused
	}{
		{models, "sub/a.gguf", realA},
		{models, "in.gguf", realA},
		{models, "subdir/a.gguf", realA},
		{filepath.Join(base, "modelslink"), "sub/a.gguf", realA},
		{models, "out.gguf", ""},
		{models, "outdir/secret", ""},
		{models, "sub", ""},
		{models, "missing.gguf", ""},
		{models, "../outside/secret", ""},
		{models, "/etc/passwd", ""},
		{models, `sub\a.gguf`, ""},
		{models, ".", ""},
		{"", "sub/a.gguf", ""},
	} {
		got, ok := modelFile(tc.root, tc.rel)
		if (tc.want == "") == ok || got != tc.want {
			t.Errorf("%s %q: %q %v, want %q", tc.root, tc.rel, got, ok, tc.want)
		}
	}
}
