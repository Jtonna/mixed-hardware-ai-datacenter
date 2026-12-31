package proxy

import (
	"os"
	"path/filepath"
	"regexp"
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
	// label is the release that carries the change, exactly as the docs
	// name it in all three places, with no date: the switch time is in
	// the release record (PR #42 release review, round 2).
	const label = "v119.5"
	const when = " (see the release record for the switch time)"
	const mix = "Medians or charts over the request log across the " + label + " release mix first-byte and first-text figures."
	i := strings.Index(profiles, "### First token")
	if i < 0 {
		t.Fatal("script-profiles.md has no First token section")
	}
	section := profiles[i:]
	if j := strings.Index(section, "\n## "); j > 0 {
		section = section[:j]
	}
	if !strings.Contains(section, "the release that carries this change, "+label+" (see [releases.md](releases.md), \""+entry+"\"; "+strings.TrimPrefix(when, " (")) {
		t.Error("script-profiles.md's First token does not point at the releases.md entry")
	}
	if strings.Contains(section, "this release") {
		t.Error(`script-profiles.md's First token says "this release" without naming it`)
	}
	// The entry stands under the release that carries it: a "Next" heading
	// before the release, a shipped one after it.
	at := strings.Index(releases, "\n- **"+entry+"**")
	if at < 0 || !strings.Contains(releases[:at], "\n## ") {
		t.Fatalf("releases.md has no %q entry under a release heading", entry)
	}
	note := releases[at+1:]
	for _, end := range []string{"\n- **", "\n## "} {
		if j := strings.Index(note, end); j >= 0 {
			note = note[:j]
		}
	}
	for _, want := range []string{"`first_token_at`", "`ttft_ms`", "`decode_tps`", "Old rows keep the old meaning", "nothing is renamed",
		"from " + label + " on" + when + ":", mix} {
		if !strings.Contains(note, want) {
			t.Errorf("the releases.md entry does not say %s", want)
		}
	}
	if strings.Contains(note, "this release") {
		t.Error(`the releases.md entry says "this release" instead of ` + label)
	}
	if !strings.Contains(section, mix) {
		t.Error("script-profiles.md's First token does not say that figures across the release mix")
	}
	runbook := read("runbook.md")
	dated := regexp.MustCompile(regexp.QuoteMeta(label) + `\s*\(\s*\d`)
	for name, doc := range map[string]string{"script-profiles.md": profiles, "releases.md": releases, "runbook.md": runbook} {
		if strings.Contains(doc, "RELEASE-LABEL") {
			t.Errorf("%s still has the RELEASE-LABEL placeholder", name)
		}
		if m := dated.FindString(doc); m != "" {
			t.Errorf("%s dates the label in brackets (%q); the date belongs in the release record", name, m)
		}
	}
	k := strings.Index(runbook, "**First token across releases.**")
	if k < 0 {
		t.Fatal(`runbook.md has no "First token across releases" paragraph`)
	}
	if para := runbook[k:]; !strings.Contains(para[:strings.Index(para, "\n\n")], label) || !strings.Contains(para[:strings.Index(para, "\n\n")], mix) {
		t.Error("the runbook's First token across releases does not name " + label + " or say that figures across it mix")
	}
}
