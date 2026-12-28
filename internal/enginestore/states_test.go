package enginestore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The rows of the staging table at settleStaging, each built on disk and
// then scanned: what is put back, what is removed, what is left alone.

var b1 = Ref{"alpha", "b1"}

// storeWithB1 is a store holding alpha/b1 (programPkg) and alpha/b2, the
// active build, so b1 can be removed.
func storeWithB1(t *testing.T) (string, *Dir) {
	t.Helper()
	root := t.TempDir()
	d := Open(root)
	for _, b := range []string{"b1", "b2"} {
		if _, err := d.Import(programPkg(t, "alpha", b)); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.SetActive(Ref{"alpha", "b2"}); err != nil {
		t.Fatal(err)
	}
	return root, d
}

// placeCopy puts a whole copy of alpha/b1 at <root>/<name>.
func placeCopy(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Rename(programPkg(t, "alpha", "b1"), dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// halfGone is a copy that a deletion stopped in: its engine.json is still
// there, one platform file is not.
func halfGone(t *testing.T, root, name string) string {
	t.Helper()
	dir := placeCopy(t, root, name)
	if err := os.Remove(filepath.Join(dir, "linux-x86_64-cuda", "engine-server")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func moveBuildTo(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Rename(filepath.Join(root, "alpha", "b1"), dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

const hex16 = "0123456789abcdef"

func TestStagingStatesAtScan(t *testing.T) {
	for _, row := range []struct {
		name string
		// make builds the state; it returns the staging folder made
		make func(t *testing.T, root string, d *Dir) string
		// listed: alpha/b1 is in the store after the scan; kept: the
		// staging folder is still there
		listed, kept bool
	}{
		{"a plain stage holding a copy, the build missing: removed, not put back", func(t *testing.T, root string, d *Dir) string {
			return moveBuildTo(t, root, stagingPrefix+hex16)
		}, false, false},
		{"an aside, the build missing (swap stopped between its renames): put back", func(t *testing.T, root string, d *Dir) string {
			return moveBuildTo(t, root, stagingPrefix+asidePrefix+hex16)
		}, true, false},
		{"an aside, the build present (swap finished): removed", func(t *testing.T, root string, d *Dir) string {
			return placeCopy(t, root, stagingPrefix+asidePrefix+hex16)
		}, true, false},
		{"a half-gone aside, the build present: removed", func(t *testing.T, root string, d *Dir) string {
			return halfGone(t, root, stagingPrefix+asidePrefix+hex16)
		}, true, false},
		{"an aside whose engine.json is unreadable, the build missing: removed, not put back", func(t *testing.T, root string, d *Dir) string {
			dir := moveBuildTo(t, root, stagingPrefix+asidePrefix+hex16)
			os.WriteFile(filepath.Join(dir, ManifestName), []byte("{"), 0o644)
			return dir
		}, false, false},
		{"a removal's trash holding a whole build, the build missing: removed, never put back", func(t *testing.T, root string, d *Dir) string {
			return moveBuildTo(t, root, stagingPrefix+"removed-"+hex16)
		}, false, false},
		{"a live aside (a merge under way), the build missing: left alone", func(t *testing.T, root string, d *Dir) string {
			name := stagingPrefix + asidePrefix + hex16
			d.markStage(name, true)
			return moveBuildTo(t, root, name)
		}, false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			root, d := storeWithB1(t)
			dir := row.make(t, root, d)
			d.Rescan()
			if _, ok := d.Get(b1); ok != row.listed {
				t.Fatalf("listed %v, want %v (problems %v)", ok, row.listed, d.Problems())
			}
			if exists(dir) != row.kept {
				t.Fatalf("staging folder kept %v, want %v", exists(dir), row.kept)
			}
			if !row.kept && len(stagingLeft(root)) != 0 {
				t.Fatalf("left: %v", stagingLeft(root))
			}
			if row.listed && len(d.Problems()) != 0 {
				t.Fatalf("problems %v", d.Problems())
			}
		})
	}
}

// A build removed on purpose does not come back from an aside a merge left
// behind (whole, or half gone with its engine.json), whatever window the
// removal stops in.
func TestRemovedBuildDoesNotComeBackFromAnAside(t *testing.T) {
	for _, row := range []struct {
		name string
		make func(t *testing.T, root string) string
		// stop: the removal's deletion of its trash stops half way
		stop bool
	}{
		{"whole aside", func(t *testing.T, root string) string { return placeCopy(t, root, stagingPrefix+asidePrefix+hex16) }, false},
		{"half-gone aside", func(t *testing.T, root string) string { return halfGone(t, root, stagingPrefix+asidePrefix+hex16) }, false},
		{"half-gone aside, the removal stops half way", func(t *testing.T, root string) string { return halfGone(t, root, stagingPrefix+asidePrefix+hex16) }, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			root, d := storeWithB1(t)
			aside := row.make(t, root)
			if row.stop {
				old := removeTree
				removeTree = func(string) error { return nil } // a deletion that does nothing: the worst half way
				t.Cleanup(func() { removeTree = old })
			}
			if _, _, err := d.Remove(b1, nil); err != nil {
				t.Fatal(err)
			}
			if exists(aside) {
				t.Fatal("the aside is still under its name after the removal")
			}
			for _, n := range stagingLeft(root) {
				if strings.HasPrefix(n, stagingPrefix+asidePrefix) {
					t.Fatalf("an aside is left: %v", stagingLeft(root))
				}
			}
			if row.stop {
				removeTree = os.RemoveAll
			}
			for _, dd := range []*Dir{d, Open(root)} { // a rescan, and a start
				dd.Rescan()
				if _, ok := dd.Get(b1); ok || dd.OnDisk(b1) {
					t.Fatal("the removed build came back")
				}
			}
			if left := stagingLeft(root); len(left) != 0 {
				t.Fatalf("left: %v", left)
			}
		})
	}
}

// When an aside of the build cannot be discarded, the removal is refused
// and the build stays listed and on disk.
func TestRemoveRefusedWhenAnAsideCannotBeDiscarded(t *testing.T) {
	root, d := storeWithB1(t)
	aside := placeCopy(t, root, stagingPrefix+asidePrefix+hex16)
	old := discardRename
	discardRename = func(string, string) error { return errors.New("injected failure") }
	t.Cleanup(func() { discardRename = old })
	if _, _, err := d.Remove(b1, nil); err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("remove: %v", err)
	}
	if _, ok := d.Get(b1); !ok || !d.OnDisk(b1) || !exists(aside) {
		t.Fatal("the build or its aside went")
	}
	discardRename = os.Rename
	if _, _, err := d.Remove(b1, nil); err != nil {
		t.Fatal(err)
	}
	d.Rescan()
	if _, ok := d.Get(b1); ok || len(stagingLeft(root)) != 0 {
		t.Fatalf("after the removal: listed %v, left %v", ok, stagingLeft(root))
	}
}

// A merge's old copy is discarded by way of a trash name: when the deletion
// stops half way, what is left is trash (never put back), not an aside;
// when the rename to trash fails, the aside is left whole for the next scan.
func TestMergeDiscardsItsAsideAsTrash(t *testing.T) {
	root, d := storeWithB1(t)
	withSwap(t, noExchange, nil)
	old := removeTree
	removeTree = func(dir string) error {
		if !strings.HasPrefix(filepath.Base(dir), stagingPrefix+"removed-") {
			return os.RemoveAll(dir)
		}
		os.Remove(filepath.Join(dir, "linux-x86_64-cuda", "engine-server")) // stops after one file
		return errors.New("injected failure")
	}
	t.Cleanup(func() { removeTree = old })
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
		t.Fatal(err)
	}
	removeTree = old
	left := stagingLeft(root)
	if len(left) != 1 || !strings.HasPrefix(left[0], stagingPrefix+"removed-") {
		t.Fatalf("left after the merge: %v", left)
	}
	if _, _, err := d.Remove(b1, nil); err != nil {
		t.Fatal(err)
	}
	if d2 := Open(root); d2.OnDisk(b1) || len(stagingLeft(root)) != 0 {
		t.Fatalf("after removal and start: on disk %v, left %v", d2.OnDisk(b1), stagingLeft(root))
	}

	root, d = storeWithB1(t)
	odr := discardRename
	discardRename = func(string, string) error { return errors.New("injected failure") }
	t.Cleanup(func() { discardRename = odr })
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
		t.Fatal(err)
	}
	discardRename = odr
	left = stagingLeft(root)
	if len(left) != 1 || !strings.HasPrefix(left[0], stagingPrefix+asidePrefix) || d.liveStage(left[0]) {
		t.Fatalf("left after the merge: %v", left)
	}
	d.Rescan()
	if p, ok := d.Get(b1); !ok || len(p.Platforms) != 2 || len(stagingLeft(root)) != 0 {
		t.Fatalf("after the rescan: %v %v, left %v", ok, p.Platforms, stagingLeft(root))
	}
}

// A build listed with no folder (both renames of a swap failed): an
// import, a merge and a removal of it are refused with ErrStoreChanged
// until a rescan puts it back; then the merge goes ahead and keeps the old
// platform.
func TestListedButMissingFolderIsRefusedUntilARescan(t *testing.T) {
	root, d := storeWithB1(t)
	moveBuildTo(t, root, stagingPrefix+asidePrefix+hex16)
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); !errors.Is(err, ErrStoreChanged) {
		t.Fatalf("merge: %v", err)
	}
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{}); !errors.Is(err, ErrStoreChanged) {
		t.Fatalf("import: %v", err)
	}
	if _, _, err := d.Remove(b1, nil); !errors.Is(err, ErrStoreChanged) {
		t.Fatalf("remove: %v", err)
	}
	if d.OnDisk(b1) {
		t.Fatal("a refused import made the folder")
	}
	d.Rescan()
	if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
		t.Fatal(err)
	}
	if p, _ := d.Get(b1); len(p.Platforms) != 2 {
		t.Fatalf("platforms after the merge: %v", p.Platforms)
	}
}

// A merge onto a folder that lost a listed file, or holds one of another
// size, or whose engine.json dropped a listed platform, is refused before
// anything is built; the folder is left as it is.
func TestMergeRefusedOnAnIncompleteFolder(t *testing.T) {
	for _, row := range []struct {
		name, want string
		spoil      func(final string)
	}{
		{"a file missing", "is missing", func(final string) {
			os.Remove(filepath.Join(final, "linux-x86_64-cuda", "bin", "helper"))
		}},
		{"a file of another size", "bytes, engine.json lists", func(final string) {
			os.WriteFile(filepath.Join(final, "tools", "linux-x86_64", "probe-tool"), []byte("x"), 0o755)
		}},
		{"the lib file missing", "lib/split.star is missing", func(final string) {
			os.Remove(filepath.Join(final, "lib", "split.star"))
		}},
		{"a listed platform dropped from engine.json", "no longer lists platform linux-x86_64-cuda", func(final string) {
			b, _ := os.ReadFile(filepath.Join(final, ManifestName))
			os.WriteFile(filepath.Join(final, ManifestName), []byte(strings.ReplaceAll(string(b), "linux-x86_64-cuda", "linux-x86_64-vulkan")), 0o644)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			root, d := storeWithB1(t)
			final := filepath.Join(root, "alpha", "b1")
			row.spoil(final)
			before := folderState(t, final)
			_, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true})
			if !errors.Is(err, ErrStoreChanged) || !strings.Contains(err.Error(), row.want) || !strings.Contains(err.Error(), "rescan") {
				t.Fatalf("merge: %v", err)
			}
			if folderState(t, final) != before || len(stagingLeft(root)) != 0 {
				t.Fatalf("the folder changed, or staging is left: %v", stagingLeft(root))
			}
		})
	}
}

// folderState is the folder's paths and sizes, as one string.
func folderState(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil {
			rel, _ := filepath.Rel(root, p)
			fmt.Fprintf(&b, "%s %v %d\n", rel, fi.Mode(), fi.Size())
		}
		return nil
	})
	return b.String()
}

// Remove of the active build returns its uses with ErrActive, so one answer
// gives every reason; nothing changes.
func TestRemoveOfTheActiveBuildReturnsItsUses(t *testing.T) {
	_, d := storeWithB1(t)
	b2 := Ref{"alpha", "b2"}
	uses, _, err := d.Remove(b2, func(Ref) []string { return []string{"profile p (instance loaded)", "node n1 (holds the set)"} })
	if !errors.Is(err, ErrActive) || len(uses) != 2 || uses[1] != "node n1 (holds the set)" {
		t.Fatalf("remove: %v %v", uses, err)
	}
	if _, ok := d.Get(b2); !ok || !d.OnDisk(b2) {
		t.Fatal("the active build went")
	}
}

// The reviewer's probe: a fallback merge whose discard of the old copy
// fails leaves aside 1 (one platform); a second merge whose two renames
// both fail leaves aside 2 (both platforms) and no folder. The second
// merge discards aside 1 before it starts, so the next start puts back the
// build with both platforms, every time.
func TestTwoMergesLeaveOneAside(t *testing.T) {
	for round := range 6 {
		root, d := storeWithB1(t)
		withSwap(t, noExchange, nil)
		odr := discardRename
		discardRename = func(string, string) error { return errors.New("injected failure") }
		if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
			t.Fatal(err)
		}
		discardRename = odr
		if left := stagingLeft(root); len(left) != 1 {
			t.Fatalf("round %d: after merge 1: %v", round, left)
		}
		n := 0
		withSwap(t, noExchange, func(a, b string) error {
			if n++; n >= 2 { // final -> aside works; stage -> final and the way back fail
				return errors.New("injected failure")
			}
			return os.Rename(a, b)
		})
		if _, err := importBytes(d, mergeArchive(t, "linux-arm64-vulkan"), ImportOptions{Merge: true}); err == nil || !strings.Contains(err.Error(), "kept at") {
			t.Fatalf("round %d: merge 2: %v", round, err)
		}
		withSwap(t, nil, os.Rename)
		if left := stagingLeft(root); len(left) != 1 {
			t.Fatalf("round %d: asides after merge 2: %v", round, left)
		}
		p, ok := Open(root).Get(b1)
		if !ok || len(p.Platforms) != 2 {
			t.Fatalf("round %d: put back %v with %v", round, ok, p.Platforms)
		}
		if left := stagingLeft(root); len(left) != 0 {
			t.Fatalf("round %d: left %v", round, left)
		}
	}
}

// A store that already holds two asides of one build and no folder (from
// before merges discarded earlier asides): the scan puts back the one whose
// engine.json lists more platforms, whatever their names, and on a tie the
// one whose engine.json was written later; the other is removed.
func TestScanPicksTheMostCompleteAside(t *testing.T) {
	for _, names := range [][2]string{{"0000000000000000", "ffffffffffffffff"}, {"ffffffffffffffff", "0000000000000000"}} {
		root, d := storeWithB1(t)
		if _, err := importBytes(d, mergeArchive(t, "linux-arm64-cuda"), ImportOptions{Merge: true}); err != nil {
			t.Fatal(err)
		}
		// names[0]: the build as it is now (two platforms); names[1]: an
		// older copy with one
		moveBuildTo(t, root, stagingPrefix+asidePrefix+names[0])
		placeCopy(t, root, stagingPrefix+asidePrefix+names[1])
		p, ok := Open(root).Get(b1)
		if !ok || len(p.Platforms) != 2 || len(stagingLeft(root)) != 0 {
			t.Fatalf("%v: put back %v %v, left %v", names, ok, p.Platforms, stagingLeft(root))
		}
	}
	// a tie in platforms: the later engine.json wins
	for _, newer := range []string{"0000000000000000", "ffffffffffffffff"} {
		root, _ := storeWithB1(t)
		older := "0000000000000000"
		if newer == older {
			older = "ffffffffffffffff"
		}
		moveBuildTo(t, root, stagingPrefix+asidePrefix+older)
		dir := placeCopy(t, root, stagingPrefix+asidePrefix+newer)
		mark := []byte("newer")
		os.WriteFile(filepath.Join(dir, "linux-x86_64-cuda", "bin", "marker"), mark, 0o644) // not listed: only tells them apart
		later := time.Now().Add(time.Hour)
		os.Chtimes(filepath.Join(dir, ManifestName), later, later)
		Open(root)
		if _, err := os.Stat(filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "bin", "marker")); err != nil {
			t.Fatalf("newer %s: the older aside was put back", newer)
		}
		if left := stagingLeft(root); len(left) != 0 {
			t.Fatalf("left %v", left)
		}
	}
}
