package enginestore

// Tests for the fixes of the PR #24 review (adapted from the reviewer's
// probe tests): activate racing a removal, the merge swap's fallback and a
// crash inside it, uncounted archive entries, modes of the live build's
// hard links, the copy fallback's free-space check, cancellable hashing and
// links outside the packed folder.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A build made active while its removal waits on the in-use check is not
// removed, and the engine keeps that active build.
func TestRemoveRefusedWhenActivatedMeanwhile(t *testing.T) {
	d := Open(t.TempDir())
	if _, err := d.Import(programPkg(t, "alpha", "b1")); err != nil { // b1: the engine's first build, active
		t.Fatal(err)
	}
	r2, err := d.Import(programPkg(t, "alpha", "b2"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	_, _, err = d.Remove(r2, func(Ref) []string {
		if calls++; calls == 1 {
			if e := d.SetActive(r2); e != nil {
				t.Errorf("SetActive: %v", e)
			}
		}
		return nil
	})
	if !errors.Is(err, ErrActive) {
		t.Fatalf("remove: %v", err)
	}
	if a, ok := d.Active("alpha"); !ok || a != r2 {
		t.Fatalf("active %v %v", a, ok)
	}
	if !d.OnDisk(r2) {
		t.Fatal("b2 was removed")
	}
	if _, ok := d.Get(r2); !ok {
		t.Fatal("b2 is no longer listed")
	}
	d2 := Open(d.Root())
	if a, ok := d2.Active("alpha"); !ok || a != r2 || len(d2.Problems()) != 0 {
		t.Fatalf("after reopen: %v %v %v", a, ok, d2.Problems())
	}
}

// Removing a broken build that the stored choice names keeps a choice made
// for another build while the removal waited.
func TestRemoveKeepsAChoiceMadeMeanwhile(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	r1, _ := d.Import(programPkg(t, "alpha", "b1"))
	r2, _ := d.Import(programPkg(t, "alpha", "b2"))
	if err := d.SetActive(r2); err != nil {
		t.Fatal(err)
	}
	// b2 breaks on disk: no longer loaded, still named
	os.WriteFile(filepath.Join(root, "alpha", "b2", "linux-x86_64-cuda", "engine-server"), []byte("changed!changed!x"), 0o755)
	d.Rescan()
	if _, ok := d.Get(r2); ok {
		t.Fatal("b2 still loaded")
	}
	_, removedActive, err := d.Remove(r2, func(Ref) []string {
		if e := d.SetActive(r1); e != nil {
			t.Errorf("SetActive: %v", e)
		}
		return nil
	})
	if err != nil || removedActive {
		t.Fatalf("remove: %v removedActive=%v", err, removedActive)
	}
	if a, ok := d.Active("alpha"); !ok || a != r1 {
		t.Fatalf("active %v %v: the choice made meanwhile was dropped", a, ok)
	}
}

// mergeArchive is a package of alpha/b1 (programPkg's files) under platform
// plat instead of linux-x86_64-cuda, without tools and lib.
func mergeArchive(t *testing.T, plat string) []byte {
	m := programPkg(t, "alpha", "b1")
	os.Rename(filepath.Join(m, "linux-x86_64-cuda"), filepath.Join(m, plat))
	b, _ := os.ReadFile(filepath.Join(m, "engine.json"))
	os.WriteFile(filepath.Join(m, "engine.json"), bytes.ReplaceAll(b, []byte("linux-x86_64-cuda"), []byte(plat)), 0o644)
	return packDir(t, m, false)
}

// A merge never changes the mode of a file the live build holds (its
// hard-linked inode); the added platform gets engine.json's modes.
func TestMergeLeavesLiveModes(t *testing.T) {
	root := t.TempDir()
	src := programPkg(t, "alpha", "b1")
	dst := filepath.Join(root, "alpha", "b1")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	if err := os.Rename(src, dst); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dst, "linux-x86_64-cuda", "engine-server")
	os.Chmod(live, 0o700)
	d := Open(root)
	if _, ok := d.Get(Ref{"alpha", "b1"}); !ok {
		t.Fatalf("not loaded: %v", d.Problems())
	}
	f, err := os.Open(live) // the inode a running instance holds
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	res, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true})
	if err != nil || strings.Join(res.Added, ",") != "linux-arm64-cuda" {
		t.Fatalf("merge: %v %v", err, res.Added)
	}
	after, _ := f.Stat()
	if after.Mode().Perm() != 0o700 {
		t.Fatalf("the live inode's mode changed to %v", after.Mode())
	}
	if fi, _ := os.Stat(filepath.Join(dst, "linux-arm64-cuda", "engine-server")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("added file mode %v", fi.Mode())
	}
}

// withSwap replaces the swap's steps for one test.
func withSwap(t *testing.T, ex func(string, string) (bool, error), rn func(string, string) error) {
	oe, or := swapExchange, swapRename
	if ex != nil {
		swapExchange = ex
	}
	if rn != nil {
		swapRename = rn
	}
	t.Cleanup(func() { swapExchange, swapRename = oe, or })
}

func noExchange(string, string) (bool, error) { return false, nil }

func stagingLeft(root string) []string {
	var out []string
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// Without RENAME_EXCHANGE the two-rename swap merges and leaves nothing.
func TestMergeFallbackSwap(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	if _, err := d.Import(programPkg(t, "alpha", "b1")); err != nil {
		t.Fatal(err)
	}
	withSwap(t, noExchange, nil)
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
		t.Fatal(err)
	}
	if left := stagingLeft(root); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
	p, _ := d.Get(Ref{"alpha", "b1"})
	if len(p.Platforms) != 2 {
		t.Fatalf("platforms %v", p.Platforms)
	}
}

// When the second rename and the way back both fail, the old build is kept
// aside (not deleted), the error says where, and the next rescan puts it
// back.
func TestMergeFallbackDoubleFailureKeepsTheOldBuild(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	ref, _ := d.Import(programPkg(t, "alpha", "b1"))
	final := filepath.Join(root, "alpha", "b1")
	n := 0
	withSwap(t, noExchange, func(a, b string) error {
		if n++; n >= 2 { // 1: final -> aside works; 2: stage -> final and 3: aside -> final fail
			return fmt.Errorf("rename %s: injected failure", filepath.Base(a))
		}
		return os.Rename(a, b)
	})
	_, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true})
	if err == nil || !strings.Contains(err.Error(), "the old build is kept at") {
		t.Fatalf("merge: %v", err)
	}
	left := stagingLeft(root)
	if len(left) != 1 || !strings.HasPrefix(left[0], stagingPrefix+asidePrefix) {
		t.Fatalf("staging after the failure: %v", left)
	}
	if _, err := os.Stat(filepath.Join(root, left[0], "engine.json")); err != nil {
		t.Fatalf("the old build is not kept: %v", err)
	}
	if _, err := os.Stat(final); err == nil {
		t.Fatal("the build folder exists")
	}
	withSwap(t, nil, os.Rename)
	if pr := d.Rescan(); len(pr) != 0 {
		t.Fatalf("problems %v", pr)
	}
	p, ok := d.Get(ref)
	if !ok || len(p.Platforms) != 1 {
		t.Fatalf("after the rescan: %v %v", ok, p.Platforms)
	}
	if left := stagingLeft(root); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}

// A crash between the swap's two renames leaves the old build only aside:
// the next open puts it back. An aside whose build is in place (the swap
// finished) is removed.
func TestOpenRestoresABuildLeftAside(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	ref, _ := d.Import(programPkg(t, "alpha", "b1"))
	if err := d.SetActive(ref); err != nil {
		t.Fatal(err)
	}
	aside := filepath.Join(root, stagingPrefix+asidePrefix+"0123456789abcdef")
	if err := os.Rename(filepath.Join(root, "alpha", "b1"), aside); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(root, "alpha")) // the engine folder may be gone too
	d2 := Open(root)
	if a, ok := d2.Active("alpha"); !ok || a != ref || len(d2.Problems()) != 0 {
		t.Fatalf("after open: active %v %v problems %v", a, ok, d2.Problems())
	}
	if _, err := os.Stat(aside); err == nil {
		t.Fatal("the aside is still there")
	}

	// the swap finished (build in place): the aside is the old copy, removed
	os.MkdirAll(aside, 0o755)
	os.WriteFile(filepath.Join(aside, "engine.json"), []byte(`{"schema":1,"engine":"alpha","build":"b1","runtime":"program"}`), 0o644)
	d3 := Open(root)
	if _, err := os.Stat(aside); err == nil {
		t.Fatal("a stale aside was kept")
	}
	if _, ok := d3.Get(ref); !ok {
		t.Fatalf("the build: %v", d3.Problems())
	}
	// a removal's trash is never put back
	trash := filepath.Join(root, stagingPrefix+"removed-0123456789abcdef")
	if err := os.Rename(filepath.Join(root, "alpha", "b1"), trash); err != nil {
		t.Fatal(err)
	}
	d4 := Open(root)
	if _, ok := d4.Get(ref); ok || len(stagingLeft(root)) != 0 {
		t.Fatalf("a removed build came back, or its trash stayed: %v", stagingLeft(root))
	}
}

// The archive's root folder and pax global headers are skipped, but count.
func TestSkippedEntriesAreCounted(t *testing.T) {
	src := programPkg(t, "alpha", "b1")
	for _, n := range []int{3, 5000} {
		var extra []tarEntry
		for range n {
			extra = append(extra, tarEntry{name: "./", typ: tar.TypeDir})
		}
		_, err := importBytes(Open(t.TempDir()), tarOfDir(t, src, "", extra...), ImportOptions{Limits: Limits{MaxFiles: 10}})
		if n == 3 && err != nil {
			t.Fatalf("3 root entries: %v", err)
		}
		if n == 5000 && !errors.Is(err, ErrTooLarge) {
			t.Fatalf("5000 root entries: %v", err)
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for range 5000 {
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "g", PAXRecords: map[string]string{"comment": "x"}, Format: tar.FormatPAX})
	}
	tw.Flush()
	arc := append(append([]byte{}, buf.Bytes()...), tarOfDir(t, src, "")...)
	if _, err := importBytes(Open(t.TempDir()), arc, ImportOptions{Limits: Limits{MaxFiles: 10}}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("5000 global headers: %v", err)
	}
}

// What a gzip stream expands to is capped like the archive: big pax
// records on few files are refused though the archive is small.
func TestGzipExpansionIsCapped(t *testing.T) {
	src := programPkg(t, "alpha", "b1")
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	pad := strings.Repeat("x", 900<<10)
	for i := range 6 {
		tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("linux-x86_64-cuda/pad%d", i), Typeflag: tar.TypeReg, Size: 1, Mode: 0o644,
			PAXRecords: map[string]string{"comment": pad}, Format: tar.FormatPAX})
		tw.Write([]byte("p"))
	}
	tw.Close()
	inner := append(raw.Bytes()[:raw.Len()-1024], tarOfDir(t, src, "")...) // before the end blocks
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(inner)
	zw.Close()
	lim := Limits{MaxBytes: 1 << 20, MaxFiles: 20}
	if int64(gz.Len()) > lim.WithDefaults().ArchiveCap() {
		t.Fatalf("the test archive itself is %d bytes", gz.Len())
	}
	_, err := importBytes(Open(t.TempDir()), gz.Bytes(), ImportOptions{Limits: lim})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expansion of %d bytes from %d: %v", len(inner), gz.Len(), err)
	}
}

// Where a hard link is not possible the copy is checked against the
// reserve first, and a copy (not a shared inode) gets engine.json's mode.
func TestLinkOrCopyChecksFreeSpace(t *testing.T) {
	old := linkFile
	linkFile = func(string, string) error { return errors.New("no links here") }
	t.Cleanup(func() { linkFile = old })
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	os.WriteFile(src, bytes.Repeat([]byte("a"), 4096), 0o644)
	_, err := linkOrCopy(src, filepath.Join(dir, "d1", "x"), func() (uint64, bool) { return 4096 + 100, true }, 1000)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("short: %v", err)
	}
	copied, err := linkOrCopy(src, filepath.Join(dir, "d2", "x"), func() (uint64, bool) { return 1 << 30, true }, 1000)
	if err != nil || !copied {
		t.Fatalf("copy: %v %v", copied, err)
	}

	// a merge on a store without links: the build's files are copies
	root := t.TempDir()
	d := Open(root)
	linkFile = old
	if _, err := d.Import(programPkg(t, "alpha", "b1")); err != nil {
		t.Fatal(err)
	}
	linkFile = func(string, string) error { return errors.New("no links here") }
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true, FreeBytes: func() (uint64, bool) { return 10, true }}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("merge short of space: %v", err)
	}
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
		t.Fatalf("merge with copies: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "engine-server")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("copied file mode %v", fi.Mode())
	}
}

// Verifying stops when its context ends.
func TestVerifyStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err := loadPackageStampedCtx(ctx, programPkg(t, "alpha", "b1"), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	root := t.TempDir()
	_, err = Open(root).ImportArchive(ctx, bytes.NewReader(packDir(t, programPkg(t, "alpha", "b1"), true)), ImportOptions{})
	if err == nil {
		t.Fatal("a cancelled import went ahead")
	}
	if left := stagingLeft(root); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// --follow-links packs only links whose target is inside the folder.
func TestFollowLinksStaysInsideTheFolder(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("not part of the package"), 0o644)
	for _, tc := range []struct {
		target string
		ok     bool
	}{{"server", true}, {outside, false}, {"../../secret", false}} {
		dir := t.TempDir()
		put(t, dir, "linux-amd64-cpu/server", []byte("s"))
		if tc.target == "../../secret" {
			// a relative link out of the folder
			os.WriteFile(filepath.Join(filepath.Dir(dir), "secret"), []byte("x"), 0o644)
		}
		if err := os.Symlink(tc.target, filepath.Join(dir, "linux-amd64-cpu", "link")); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		_, err := GenerateManifest(dir, ManifestOptions{Engine: "alpha", Build: "b1", FollowLinks: true})
		if (err == nil) != tc.ok {
			t.Fatalf("link to %q: %v", tc.target, err)
		}
		if !tc.ok && !strings.Contains(err.Error(), "outside the folder") {
			t.Fatalf("link to %q: %v", tc.target, err)
		}
	}
}
