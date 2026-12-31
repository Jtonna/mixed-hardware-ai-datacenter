package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// profileOnFile never looks at a model path the path rule refuses; a path
// that keeps the rule is matched by the file it leads to.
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
	naming := func(model string) *config.ProfileSpec {
		p := &config.ProfileSpec{}
		b, _ := json.Marshal(map[string]string{"model": model})
		if err := json.Unmarshal(b, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for model, target := range map[string]os.FileInfo{"../outside.gguf": outside, ".hidden/b.gguf": hidden, "./a.gguf": a} {
		if profileOnFile(root, naming(model), target) {
			t.Fatalf("%q was looked at", model)
		}
	}
	if !profileOnFile(root, naming("a.gguf"), a) {
		t.Fatal("a.gguf is not matched")
	}
}
