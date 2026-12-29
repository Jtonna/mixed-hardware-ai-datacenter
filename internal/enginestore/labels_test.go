package enginestore

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func strp(s string) *string { return &s }

// The build digest (digest.go, whose form TestBuildDigestCanonicalForm
// pins) covers every part of a package, its name included, and not its
// labels; the platform digests (platformdigest.go) leave the name out and
// change only with their own platform.
func TestBuildDigest(t *testing.T) {
	d := Open(t.TempDir())
	get := func(engine, build string, change func(dir string)) Package {
		t.Helper()
		st := d
		if change != nil {
			st = Open(t.TempDir()) // the same name as base in a store of its own
		}
		dir := programPkg(t, engine, build)
		if change != nil {
			change(dir)
		}
		ref, err := st.Import(dir)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := st.Get(ref)
		return p
	}
	base := get("alpha", "b1", nil)
	digest := BuildDigest(base)
	if len(digest) != 64 || BuildDigest(base) != digest {
		t.Fatalf("not a stable sha256: %q", digest)
	}
	// the same bytes under another name: another build digest, the same
	// platform digests
	other := get("beta", "b1", nil)
	if BuildDigest(other) == digest {
		t.Fatal("the build digest does not see the name")
	}
	if !maps.Equal(PlatformDigests(other), PlatformDigests(base)) || !maps.Equal(ToolsDigests(other), ToolsDigests(base)) {
		t.Fatal("a platform digest depends on the name")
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
	for _, c := range []struct {
		rel, content    string
		platform, tools bool // which per-platform digest the change moves
	}{
		{"linux-x86_64-cuda/engine-server", "server-binary-XX", true, false}, // same sizes: only the bytes differ
		{"tools/linux-x86_64/probe-tool", "tool-binarX", false, true},
		{"lib/split.star", "def plan(req, fleet): fail\n", false, false},
	} {
		p := get("alpha", "b1", rewrite(c.rel, c.content)) // alpha/b1: base but for the change
		if BuildDigest(p) == digest {
			t.Errorf("%s changed, the build digest did not", c.rel)
		}
		if maps.Equal(PlatformDigests(p), PlatformDigests(base)) == c.platform || maps.Equal(ToolsDigests(p), ToolsDigests(base)) == c.tools {
			t.Errorf("%s: platform digests %v / %v, tools %v / %v", c.rel, PlatformDigests(p), PlatformDigests(base), ToolsDigests(p), ToolsDigests(base))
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
	// removing the build), even one bound to the very bytes imported next,
	// is dropped by this code's import of a new build of that name
	next := programPkg(t, "alpha", "b1")
	scratch := Open(t.TempDir())
	ref, err := scratch.Import(next)
	if err != nil {
		t.Fatal(err)
	}
	nextPkg, _ := scratch.Get(ref)
	os.MkdirAll(filepath.Dir(d.labelsPath(b1)), 0o755)
	os.WriteFile(d.labelsPath(b1), []byte(`{"schema":1,"digest":"`+BuildDigest(nextPkg)+`","tags":["stale"]}`), 0o644)
	if _, err := d.Import(next); err != nil {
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
		{"a right-to-left override", LabelEdit{Note: strp("ok\u202eevil")}},
		{"a left-to-right isolate", LabelEdit{Note: strp("ok\u2066x")}},
		{"a line separator", LabelEdit{Note: strp("a\u2028b")}},
		{"a paragraph separator", LabelEdit{Note: strp("a\u2029b")}},
		{"a zero-width space", LabelEdit{Note: strp("a\u200bb")}},
		{"a byte-order mark", LabelEdit{Note: strp("\ufeffa")}},
		{"a no-break space", LabelEdit{Note: strp("a\u00a0b")}},
		{"a private-use character", LabelEdit{Note: strp("a\ue000")}},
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

// replaceByHand does what a scheduler from before labels does to remove a
// build and import another under its name (merge.go Remove, source.go
// Import at a46e28e: the folder and its stamp go, the label file stays;
// the new folder is put in place), or what a person does who copies a
// package folder in: the store's code is not told.
func replaceByHand(t *testing.T, root string, ref Ref, pkgDir string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(root, ref.Engine, ref.Build)); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(root, stampDir, ref.Engine, ref.Build+".json"))
	os.MkdirAll(filepath.Join(root, ref.Engine, ref.Build), 0o755)
	if err := LocalFolder(pkgDir).Materialize(context.Background(), filepath.Join(root, ref.Engine, ref.Build)); err != nil {
		t.Fatal(err)
	}
}

// otherBytes is alpha/<build> with a server of other bytes.
func otherBytes(t *testing.T, build string) string {
	t.Helper()
	dir := programPkg(t, "alpha", build)
	srv := filepath.Join(dir, "linux-x86_64-cuda", "engine-server")
	old, _ := os.ReadFile(srv)
	other := []byte(strings.Repeat("Z", len(old)))
	os.WriteFile(srv, other, 0o755)
	b, _ := os.ReadFile(filepath.Join(dir, "engine.json"))
	os.WriteFile(filepath.Join(dir, "engine.json"), []byte(strings.ReplaceAll(string(b), sum(old), sum(other))), 0o644)
	return dir
}

// Labels are bound to the bytes they were set on (review M1): a build put
// under the name by code that does not know labels, with other bytes, does
// not show them, at a start or at a rescan, and their file is removed; the
// same bytes put back keep them.
func TestLabelsBoundToContent(t *testing.T) {
	root, d := storeWithB1(t) // alpha b1, b2 (b2 active)
	b1 := Ref{"alpha", "b1"}
	tag := func() {
		t.Helper()
		if _, _, err := d.EditLabels(b1, LabelEdit{Add: []string{"stable"}, Note: strp("passed the canary")}); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(when string) {
		t.Helper()
		if l := d.Labels(b1); len(l.Tags) != 0 || l.Note != "" {
			t.Fatalf("%s: other bytes under b1 show %+v", when, l)
		}
		if exists(d.labelsPath(b1)) {
			t.Fatalf("%s: the stale label file was kept", when)
		}
	}
	tag()
	before, _ := d.Get(b1)

	// 1. the previous scheduler removes b1 and imports other bytes as b1;
	// this code starts on the store
	replaceByHand(t, root, b1, otherBytes(t, "b1"))
	d = Open(root)
	if now, ok := d.Get(b1); !ok || BuildDigest(now) == BuildDigest(before) {
		t.Fatalf("the replacement did not load as other bytes: %v", ok)
	}
	gone("after a restart")

	// 2. a folder copied in by hand, then a rescan of the running store
	tag()
	replaceByHand(t, root, b1, programPkg(t, "alpha", "b1"))
	d.Rescan()
	gone("after a rescan")

	// 3. the same bytes put back keep their labels
	tag()
	replaceByHand(t, root, b1, programPkg(t, "alpha", "b1"))
	d.Rescan()
	if l := d.Labels(b1); !l.HasTag("stable") || l.Note != "passed the canary" {
		t.Fatalf("the same bytes lost their labels: %+v", l)
	}
	if len(d.Problems()) != 0 {
		t.Fatalf("problems: %v", d.Problems())
	}
}

// A merge by this code moves the labels to the merged digest and says so.
func TestLabelsCarriedOverAMerge(t *testing.T) {
	_, d := storeWithB1(t)
	b1 := Ref{"alpha", "b1"}
	d.EditLabels(b1, LabelEdit{Add: []string{"stable"}})
	res, err := importBytes(d, mergeArchive(t, "linux-arm64"), ImportOptions{Merge: true})
	if err != nil || res.LabelsCarried == nil || !res.LabelsCarried.HasTag("stable") {
		t.Fatalf("merge: %+v %v", res, err)
	}
	merged, _ := d.Get(b1)
	f, ok := d.readLabelsFile(b1)
	if !ok || f.Digest != BuildDigest(merged) || !d.Labels(b1).HasTag("stable") {
		t.Fatalf("label file %+v %v, merged digest %s", f, ok, BuildDigest(merged))
	}
	// a merge of a build with no labels carries none
	res, err = importBytes(d, mergeArchive(t, "linux-riscv64"), ImportOptions{Merge: true})
	if err != nil || res.LabelsCarried == nil {
		t.Fatalf("second merge, still labelled: %+v %v", res, err)
	}
	d.EditLabels(b1, LabelEdit{Remove: []string{"stable"}})
	if res, err = importBytes(d, mergeArchive(t, "linux-ppc64"), ImportOptions{Merge: true}); err != nil || res.LabelsCarried != nil {
		t.Fatalf("a merge of an unlabelled build: %+v %v", res, err)
	}
}

// The cached digests (digestcache.go) are always those of the build listed
// now: after an import, a merge, a hand replacement and a rescan, and a
// removal.
func TestDigestsCacheFollowsTheStore(t *testing.T) {
	root, d := storeWithB1(t)
	b1 := Ref{"alpha", "b1"}
	current := func(when string) {
		t.Helper()
		p, listed := d.Get(b1)
		dg, cached := d.Digests(b1)
		if listed != cached {
			t.Fatalf("%s: listed %v, cached %v", when, listed, cached)
		}
		if !listed {
			return
		}
		want := DigestsOf(p)
		if dg.Build != want.Build || !maps.Equal(dg.Platforms, want.Platforms) || !maps.Equal(dg.Tools, want.Tools) {
			t.Fatalf("%s: cached %+v, want %+v", when, dg, want)
		}
	}
	current("after an import")
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64"), ImportOptions{Merge: true}); err != nil {
		t.Fatal(err)
	}
	current("after a merge")
	replaceByHand(t, root, b1, otherBytes(t, "b1"))
	d.Rescan()
	current("after a rescan of other bytes")
	if _, err := importBytes(d, packDir(t, programPkg(t, "alpha", "b7"), true), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Digests(Ref{"alpha", "b7"}); !ok {
		t.Fatal("an archive import is not cached")
	}
	if _, _, err := d.Remove(b1, nil); err != nil {
		t.Fatal(err)
	}
	current("after a removal")
	// a caller cannot change the cache through what it is given
	dg, _ := d.Digests(Ref{"alpha", "b2"})
	for k := range dg.Platforms {
		dg.Platforms[k] = "x"
	}
	if again, _ := d.Digests(Ref{"alpha", "b2"}); again.Platforms["linux-x86_64-cuda"] == "x" {
		t.Fatal("the cache was changed through a returned map")
	}
}
