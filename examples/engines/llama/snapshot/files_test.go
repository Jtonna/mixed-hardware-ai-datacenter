package snapshot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The mapping is refused in a repository however the path gets there
// (review M5): through a symlinked folder, as a symlink itself, in a bare
// repository, in a worktree (a .git file), and under folders that do not
// exist yet.
func TestMappingRefusedInARepositoryThroughLinks(t *testing.T) {
	dir := t.TempDir()
	mk := func(p string) string {
		t.Helper()
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(filepath.Join(dir, target), filepath.Join(dir, name)); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
	}
	mk("repo/.git")
	mk("repo/sub")
	write("repo/sub/real.json", "{}")
	mk("bare.git/objects")
	write("bare.git/HEAD", "ref: refs/heads/main\n")
	mk("wt/sub")
	write("wt/.git", "gitdir: /elsewhere\n")
	mk("private")
	link("repo/sub", "into-repo")
	link("repo/sub/real.json", "private/linked.json")

	refused := map[string]string{
		"into-repo/map.json":            "inside the git repository",
		"into-repo/new/deeper/map.json": "inside the git repository",
		"private/linked.json":           "is a symlink",
		"bare.git/map.json":             "inside the git repository",
		"bare.git/x/y/map.json":         "inside the git repository",
		"wt/sub/map.json":               "inside the git repository",
		"repo/map.json":                 "inside the git repository",
	}
	for p, want := range refused {
		if err := mappingRefusal(filepath.Join(dir, p)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", p, err, want)
		}
	}
	for _, p := range []string{"private/map.json", "private/new/map.json"} {
		if err := mappingRefusal(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s: %v, want allowed", p, err)
		}
	}
}
