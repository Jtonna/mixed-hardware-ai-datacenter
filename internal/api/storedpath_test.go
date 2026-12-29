package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// profileOnFile never looks at a model path the path rule refuses, even
// when it would reach the file (from outside the models folder or through
// a dot-folder); a path that keeps the rule is matched as before.
func TestProfileOnFile_RefusedPathNotLooked(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "models")
	os.MkdirAll(filepath.Join(root, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(root, "a.gguf"), []byte("GGUF"), 0o644)
	os.WriteFile(filepath.Join(base, "outside.gguf"), []byte("GGUF"), 0o644)
	os.WriteFile(filepath.Join(root, ".hidden", "b.gguf"), []byte("GGUF"), 0o644)
	outside, _ := os.Stat(filepath.Join(base, "outside.gguf"))
	hidden, _ := os.Stat(filepath.Join(root, ".hidden", "b.gguf"))
	a, _ := os.Stat(filepath.Join(root, "a.gguf"))
	for model, target := range map[string]os.FileInfo{"../outside.gguf": outside, ".hidden/b.gguf": hidden, "./a.gguf": a} {
		if profileOnFile(root, &config.ProfileSpec{Model: model}, target) {
			t.Fatalf("%q was looked at", model)
		}
	}
	if !profileOnFile(root, &config.ProfileSpec{Model: "a.gguf"}, a) {
		t.Fatal("a.gguf is not matched")
	}
}
