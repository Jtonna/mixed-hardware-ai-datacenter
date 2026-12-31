package config

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The switch that lets the tests run built-in profiles is never set by
// shipped code: only its own file and the one of the end-to-end build tag
// name it, besides the development harness (cmd/devcluster, in no image and
// no release), and nothing that builds a release uses that tag.
func TestShippedCodeNeverRunsBuiltinProfiles(t *testing.T) {
	root := filepath.Join("..", "..")
	const (
		name = "BuiltinForTests"
		tag  = "potluck_e2e"
	)
	read := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		isGo := strings.HasSuffix(rel, ".go")
		builds := !isGo && (strings.HasPrefix(rel, "scripts/") || strings.HasPrefix(rel, "deploy/") || strings.HasPrefix(rel, ".github/"))
		if strings.HasSuffix(rel, "_test.go") || !(isGo || builds) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		read++
		if builds {
			if bytes.Contains(b, []byte(tag)) {
				t.Errorf("%s builds with the tag %s", rel, tag)
			}
			return nil
		}
		if !bytes.Contains(b, []byte(name)) && !bytes.Contains(b, []byte("builtinOn")) {
			return nil
		}
		switch {
		case rel == "internal/config/unsupported.go", strings.HasPrefix(rel, "cmd/devcluster/"):
		case rel == "internal/config/builtin_e2e.go":
			if !bytes.HasPrefix(b, []byte("//go:build "+tag+"\n")) {
				t.Errorf("%s has no build tag", rel)
			}
		default:
			t.Errorf("%s names %s", rel, name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if read < 300 {
		t.Fatalf("read %d files: the walk does not see the repository", read)
	}
}
