package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The first-token change names its release: script-profiles.md points at
// the releases.md entry, which says what changes in the stored and shown
// figures, and no sentence says "this release" without that pointer.
func TestFirstTokenReleaseNamed(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "docs", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	profiles, releases := read("script-profiles.md"), read("releases.md")
	const entry = "First token is the first generated text"
	i := strings.Index(profiles, "### First token")
	if i < 0 {
		t.Fatal("script-profiles.md has no First token section")
	}
	section := profiles[i:]
	if j := strings.Index(section, "\n## "); j > 0 {
		section = section[:j]
	}
	if !strings.Contains(section, "the release that carries this change (see [releases.md](releases.md), \""+entry+"\")") {
		t.Error("script-profiles.md's First token does not point at the releases.md entry")
	}
	if strings.Contains(section, "this release") {
		t.Error(`script-profiles.md's First token says "this release" without naming it`)
	}
	next := releases[strings.Index(releases, "## Next scheduler release"):]
	next = next[:strings.Index(next[3:], "\n## ")+3]
	if !strings.Contains(next, "**"+entry+"**") {
		t.Fatalf("releases.md's next release has no %q entry", entry)
	}
	for _, want := range []string{"`first_token_at`", "`ttft_ms`", "`decode_tps`", "Old rows keep the old meaning", "nothing is renamed"} {
		if !strings.Contains(next, want) {
			t.Errorf("the releases.md entry does not say %s", want)
		}
	}
}
