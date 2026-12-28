package enginestore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func strp(s string) *string { return &s }

// The build digest covers every part of a package and nothing of its name
// or its labels; the platform digests are PlatformDigest's.
func TestBuildDigest(t *testing.T) {
	d := Open(t.TempDir())
	get := func(engine, build string, change func(dir string)) Package {
		t.Helper()
		dir := programPkg(t, engine, build)
		if change != nil {
			change(dir)
		}
		ref, err := d.Import(dir)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := d.Get(ref)
		return p
	}
	base := get("alpha", "b1", nil)
	digest := BuildDigest(base)
	if len(digest) != 64 || BuildDigest(base) != digest {
		t.Fatalf("not a stable sha256: %q", digest)
	}
	// the same bytes under another name: the same digest
	if other := get("beta", "b1", nil); BuildDigest(other) != digest {
		t.Fatal("the digest depends on the name")
	}
	if got, _ := PlatformDigest(base, "linux-x86_64-cuda"); PlatformDigests(base)["linux-x86_64-cuda"] != got || len(PlatformDigests(base)) != 1 {
		t.Fatalf("platform digests %v", PlatformDigests(base))
	}
	if len(ToolsDigests(base)) != 1 || ToolsDigests(base)["linux-x86_64"] == "" {
		t.Fatalf("tools digests %v", ToolsDigests(base))
	}
	// each part changes it: a platform file, a tool, a lib file
	rewrite := func(rel, content string) func(string) {
		return func(dir string) {
			b, _ := os.ReadFile(filepath.Join(dir, "engine.json"))
			old, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
			os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(content), 0o644)
			if len(old) != len(content) {
				t.Fatalf("%s: keep the size (%d bytes)", rel, len(old))
			}
			os.WriteFile(filepath.Join(dir, "engine.json"), []byte(strings.ReplaceAll(string(b), sum(old), sum([]byte(content)))), 0o644)
		}
	}
	for i, c := range []struct{ rel, content string }{
		{"linux-x86_64-cuda/engine-server", "server-binary-XX"}, // same sizes: only the bytes differ
		{"tools/linux-x86_64/probe-tool", "tool-binarX"},
		{"lib/split.star", "def plan(req, fleet): fail\n"},
	} {
		p := get("e"+itoa(i), "b1", rewrite(c.rel, c.content)) // b1: the same bytes as base but for the change
		if BuildDigest(p) == digest {
			t.Errorf("%s changed, the digest did not", c.rel)
		}
	}
	// labels are not content
	if _, _, err := d.EditLabels(base.Ref, LabelEdit{Add: []string{"stable"}, Note: strp("x")}); err != nil {
		t.Fatal(err)
	}
	if p, _ := d.Get(base.Ref); BuildDigest(p) != digest {
		t.Fatal("a label changed the digest")
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// Labels are kept by a rescan, a restart and a merge; removed with the
// build; and a new build under a removed build's name starts with none.
func TestLabelsLifecycle(t *testing.T) {
	root, d := storeWithB1(t) // alpha b1, b2 (b2 active)
	b1 := Ref{"alpha", "b1"}
	before, after, err := d.EditLabels(b1, LabelEdit{Add: []string{"stable", "canary", "stable"}, Note: strp("the one that works")})
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Tags) != 0 || !slices.Equal(after.Tags, []string{"canary", "stable"}) || after.Note != "the one that works" {
		t.Fatalf("before %+v after %+v", before, after)
	}
	same := func(when string, want Labels) {
		t.Helper()
		got := d.Labels(b1)
		if !slices.Equal(got.Tags, want.Tags) || got.Note != want.Note {
			t.Fatalf("%s: %+v, want %+v", when, got, want)
		}
	}
	same("after the edit", after)
	d.Rescan()
	same("after a rescan", after)
	d = Open(root)
	same("after a restart", after)
	if res, err := importBytes(d, mergeArchive(t, "linux-arm64"), ImportOptions{Merge: true}); err != nil || len(res.Added) != 1 {
		t.Fatalf("merge: %+v %v", res, err)
	}
	same("after a merge", after)
	if len(d.Problems()) != 0 {
		t.Fatalf("labels made problems: %v", d.Problems())
	}

	// remove and replace: -canary +old, the note kept
	if _, after, err = d.EditLabels(b1, LabelEdit{Add: []string{"old"}, Remove: []string{"canary"}}); err != nil {
		t.Fatal(err)
	}
	same("after -canary +old", Labels{Tags: []string{"old", "stable"}, Note: "the one that works"})
	// a whole set and a cleared note
	if _, _, err = d.EditLabels(b1, LabelEdit{Tags: &[]string{"x"}, Note: strp("")}); err != nil {
		t.Fatal(err)
	}
	same("after tags [x]", Labels{Tags: []string{"x"}})
	// no labels left: no file
	if _, _, err = d.EditLabels(b1, LabelEdit{Remove: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if exists(d.labelsPath(b1)) {
		t.Fatal("an empty label file was kept")
	}

	// removed with the build
	d.EditLabels(b1, LabelEdit{Add: []string{"doomed"}})
	if _, _, err := d.Remove(b1, nil); err != nil {
		t.Fatal(err)
	}
	if exists(d.labelsPath(b1)) || exists(filepath.Dir(d.labelsPath(b1))) {
		t.Fatal("the labels outlived the build")
	}
	if _, _, err := d.EditLabels(b1, LabelEdit{Add: []string{"x"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("labels for a removed build: %v", err)
	}
	// a label file left behind (by a scheduler that did not know labels
	// removing the build) is not inherited by a new build of that name
	os.MkdirAll(filepath.Dir(d.labelsPath(b1)), 0o755)
	os.WriteFile(d.labelsPath(b1), []byte(`{"schema":1,"tags":["stale"]}`), 0o644)
	if _, err := d.Import(programPkg(t, "alpha", "b1")); err != nil {
		t.Fatal(err)
	}
	same("a new build under the old name", Labels{Tags: []string{}})
	if _, err := importBytes(d, packDir(t, programPkg(t, "alpha", "b9"), true), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if l := d.Labels(Ref{"alpha", "b9"}); len(l.Tags) != 0 {
		t.Fatalf("an archive import started with labels: %+v", l)
	}
}

func TestLabelsRefused(t *testing.T) {
	_, d := storeWithB1(t)
	b1 := Ref{"alpha", "b1"}
	if _, _, err := d.EditLabels(b1, LabelEdit{Add: []string{"keep"}, Note: strp("kept")}); err != nil {
		t.Fatal(err)
	}
	many := make([]string, MaxTags)
	for i := range many {
		many[i] = "t" + itoa(i)
	}
	for _, c := range []struct {
		name string
		e    LabelEdit
	}{
		{"upper case", LabelEdit{Add: []string{"Stable"}}},
		{"empty", LabelEdit{Add: []string{""}}},
		{"leading dash", LabelEdit{Add: []string{"-x"}}},
		{"a slash", LabelEdit{Add: []string{"a/b"}}},
		{"33 characters", LabelEdit{Add: []string{strings.Repeat("a", 33)}}},
		{"an invalid remove", LabelEdit{Remove: []string{"A"}}},
		{"an invalid set", LabelEdit{Tags: &[]string{"ok", "NOT"}}},
		{"17 tags", LabelEdit{Add: many}},
		{"a 201-byte note", LabelEdit{Note: strp(strings.Repeat("n", 201))}},
		{"a newline in the note", LabelEdit{Note: strp("one\ntwo")}},
		{"a tab in the note", LabelEdit{Note: strp("one\ttwo")}},
		{"a note that is not UTF-8", LabelEdit{Note: strp("\xff")}},
	} {
		if _, _, err := d.EditLabels(b1, c.e); !errors.Is(err, ErrLabel) {
			t.Errorf("%s: %v, want ErrLabel", c.name, err)
		}
	}
	if l := d.Labels(b1); !slices.Equal(l.Tags, []string{"keep"}) || l.Note != "kept" {
		t.Fatalf("a refused edit changed the labels: %+v", l)
	}
	// the limits themselves pass
	if _, _, err := d.EditLabels(b1, LabelEdit{Tags: &many, Note: strp(strings.Repeat("é", 100))}); err != nil {
		t.Fatalf("16 tags and a 200-byte note: %v", err)
	}
	if _, _, err := d.EditLabels(Ref{"alpha", "nope"}, LabelEdit{Add: []string{"x"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown build: %v", err)
	}
	if _, _, err := Open("").EditLabels(b1, LabelEdit{Add: []string{"x"}}); !errors.Is(err, ErrNoRoot) {
		t.Fatalf("no root: %v", err)
	}
}

// A label file edited by hand into something invalid is shown as no
// labels; it never stops the build from loading.
func TestLabelsUnreadableFileIsNoLabels(t *testing.T) {
	_, d := storeWithB1(t)
	b1 := Ref{"alpha", "b1"}
	os.MkdirAll(filepath.Dir(d.labelsPath(b1)), 0o755)
	for _, body := range []string{`{`, `{"schema":2,"tags":["a"]}`, `{"schema":1,"tags":["UPPER"]}`} {
		os.WriteFile(d.labelsPath(b1), []byte(body), 0o644)
		if l := d.Labels(b1); len(l.Tags) != 0 || l.Tags == nil {
			t.Errorf("%s: %+v", body, l)
		}
		d.Rescan()
		if _, ok := d.Get(b1); !ok || len(d.Problems()) != 0 {
			t.Fatalf("%s: the build did not load: %v", body, d.Problems())
		}
	}
}

// What a scheduler from before labels reads of a store that has them: it
// keeps the same .active.json and stamps (unchanged formats), and its scan
// skips every name starting with a dot, so .labels is not an engine and
// not a problem. This test parses the files the way the old code does,
// with the old code's own structs (activeDoc, stampFile: not changed by
// this commit), and checks the scan rule it shares.
func TestLabelledStoreReadsAsBefore(t *testing.T) {
	root, d := storeWithB1(t)
	d.EditLabels(Ref{"alpha", "b1"}, LabelEdit{Add: []string{"stable"}, Note: strp("n")})
	var act activeDoc
	b, _ := os.ReadFile(filepath.Join(root, activeFile))
	if err := json.Unmarshal(b, &act); err != nil || act.Active["alpha"] != "b2" || strings.Contains(string(b), "stable") {
		t.Fatalf(".active.json: %s %v", b, err)
	}
	var st stampFile
	b, _ = os.ReadFile(filepath.Join(root, stampDir, "alpha", "b1.json"))
	if err := json.Unmarshal(b, &st); err != nil || st.Schema != stampSchema || strings.Contains(string(b), "stable") {
		t.Fatalf("stamp: %s %v", b, err)
	}
	if !strings.HasPrefix(labelsDir, ".") || strings.HasPrefix(labelsDir, stagingPrefix) {
		t.Fatalf("%s must start with a dot and not be a staging name", labelsDir)
	}
	// the package folders hold only what engine.json lists
	if exists(filepath.Join(root, "alpha", "b1", ".labels.json")) {
		t.Fatal("labels inside the package folder")
	}
	again := Open(root)
	if len(again.List()) != 2 || len(again.Problems()) != 0 {
		t.Fatalf("list %d problems %v", len(again.List()), again.Problems())
	}
}
