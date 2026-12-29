package enginestore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// An engine's only build is its active build (the first import makes it
// so) and no route makes another active: RemoveBuild lets it go when nothing
// uses it, and the engine leaves the store with it. Remove still refuses.
func TestRemoveBuild_TheLastBuildMayGo(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.Import(programPkg(t, "beta", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.Active("alpha"); !ok || a != ref {
		t.Fatalf("the first import is not active: %v %v", a, ok)
	}
	if _, _, err := d.Remove(ref, nil); !errors.Is(err, ErrActive) {
		t.Fatalf("Remove of the active build: %v, want ErrActive", err)
	}
	var lasts []bool
	uses, removedActive, err := d.RemoveBuild(ref, func(r Ref, last bool) []string { lasts = append(lasts, last); return nil })
	if err != nil || len(uses) != 0 || !removedActive {
		t.Fatalf("RemoveBuild: %v %v %v", uses, removedActive, err)
	}
	if len(lasts) != 2 || !lasts[0] || !lasts[1] {
		t.Fatalf("inUse asked %v, want twice with last", lasts)
	}
	if _, ok := d.Get(ref); ok || d.OnDisk(ref) {
		t.Fatal("the build is still there")
	}
	if _, ok := d.Active("alpha"); ok {
		t.Fatal("the engine still has an active build")
	}
	if _, err := os.Stat(filepath.Join(d.root, "alpha")); !os.IsNotExist(err) {
		t.Fatalf("the engine's folder is left: %v", err)
	}
	// the stored choice no longer names the engine; the other engine's stays
	b, _ := os.ReadFile(filepath.Join(d.root, ".active.json"))
	if a, ok := d.Active("beta"); !ok || a != other || len(d.Problems()) != 0 {
		t.Fatalf("beta %v %v, problems %v", a, ok, d.Problems())
	}
	if raw := string(b); !json.Valid(b) || strings.Contains(raw, `"alpha"`) {
		t.Fatalf(".active.json: %s", raw)
	}
	// a reopened store (the next start) agrees
	d2 := Open(d.root)
	if _, ok := d2.Active("alpha"); ok || len(d2.List()) != 1 || len(d2.Problems()) != 0 {
		t.Fatalf("reopened: %v %v", d2.List(), d2.Problems())
	}
	// the engine can come back: its first build is active again
	if ref2, err := d.Import(programPkg(t, "alpha", "b1")); err != nil {
		t.Fatal(err)
	} else if a, ok := d.Active("alpha"); !ok || a != ref2 {
		t.Fatalf("re-import: %v %v", a, ok)
	}
}

// With another build listed, the active build is refused as before, the
// caller is told it is not the last, and a use refuses the last build.
func TestRemoveBuild_NotTheLastOrInUse(t *testing.T) {
	d := Open(t.TempDir())
	b1, _ := d.Import(programPkg(t, "alpha", "b1"))
	b2, err := d.Import(programPkg(t, "alpha", "b2"))
	if err != nil {
		t.Fatal(err)
	}
	var last []bool
	ask := func(r Ref, l bool) []string { last = append(last, l); return nil }
	if _, _, err := d.RemoveBuild(b1, ask); !errors.Is(err, ErrActive) || len(last) != 1 || last[0] {
		t.Fatalf("active with another build: %v, asked %v", err, last)
	}
	last = nil
	if _, removedActive, err := d.RemoveBuild(b2, ask); err != nil || removedActive || len(last) != 2 || last[0] || last[1] {
		t.Fatalf("the inactive build: %v %v, asked %v", err, removedActive, last)
	}
	// b1 is now the last: a use refuses it and leaves it listed and active
	uses, _, err := d.RemoveBuild(b1, func(r Ref, l bool) []string {
		if !l {
			t.Error("not told it is the last build")
		}
		return []string{"profile p (instance loaded)"}
	})
	if !errors.Is(err, ErrInUse) || len(uses) != 1 {
		t.Fatalf("in use: %v %v", uses, err)
	}
	if a, ok := d.Active("alpha"); !ok || a != b1 {
		t.Fatal("a refused removal changed the active build")
	}
	// a use that appears between the two questions puts the build back
	n := 0
	if _, _, err := d.RemoveBuild(b1, func(Ref, bool) []string {
		if n++; n == 2 {
			return []string{"profile q (script running)"}
		}
		return nil
	}); !errors.Is(err, ErrInUse) {
		t.Fatalf("a use after the unlisting: %v", err)
	}
	if a, ok := d.Active("alpha"); !ok || a != b1 || !d.OnDisk(b1) {
		t.Fatal("the build is not back as the active build")
	}
}

// The race between a removal of an engine's last build and a load that
// starts meanwhile. A load registers its use first (the scheduler marks a
// profile's script as running before the script resolves any engine), then
// resolves the engine's active build, as an unpinned load("@alpha//...")
// does. Whatever the order, never both: a removal that succeeds while the
// load got the build. Run with -race.
func TestRemoveBuild_RaceWithALoadStarting(t *testing.T) {
	for i := 0; i < 200; i++ {
		d := Open(t.TempDir())
		ref, err := d.Import(programPkg(t, "alpha", "b1"))
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		loading, got := false, false
		var wg sync.WaitGroup
		wg.Add(2)
		start := make(chan struct{})
		var removeErr error
		go func() {
			defer wg.Done()
			<-start
			mu.Lock()
			loading = true // the use is registered before anything resolves
			mu.Unlock()
			a, ok := d.Active("alpha")
			if ok {
				if _, ok = d.Get(a); ok {
					mu.Lock()
					got = true // an instance of the build from here on
					mu.Unlock()
				}
			}
			if !ok {
				mu.Lock()
				loading = false // the load failed: "no engine"; its use ends
				mu.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _, removeErr = d.RemoveBuild(ref, func(Ref, bool) []string {
				mu.Lock()
				defer mu.Unlock()
				if loading || got {
					return []string{"profile p (script running)"}
				}
				return nil
			})
		}()
		close(start)
		wg.Wait()
		switch {
		case removeErr == nil && got:
			t.Fatalf("round %d: the build was removed while a load got it", i)
		case removeErr != nil && !errors.Is(removeErr, ErrInUse):
			t.Fatalf("round %d: %v", i, removeErr)
		case removeErr != nil && (!d.OnDisk(ref) || !func() bool { a, ok := d.Active("alpha"); return ok && a == ref }()):
			t.Fatalf("round %d: refused, but the build is not back as active", i)
		}
	}
}

// The two orders of the race, forced. A load that starts after the first
// question and before the unlisting gets the build: the second question
// sees it, and the build is back. A load that starts after the unlisting
// finds no engine: the removal goes ahead and the load got nothing.
func TestRemoveBuild_ALoadBetweenTheQuestions(t *testing.T) {
	for _, at := range []int{1, 2} {
		d := Open(t.TempDir())
		ref, err := d.Import(programPkg(t, "alpha", "b1"))
		if err != nil {
			t.Fatal(err)
		}
		loading, got := false, false
		load := func() { // the scheduler's order: the use first, then the resolution
			loading = true
			if a, ok := d.Active("alpha"); ok {
				_, got = d.Get(a)
			}
			loading = got
		}
		n := 0
		_, _, err = d.RemoveBuild(ref, func(Ref, bool) []string {
			n++
			var out []string
			if loading || got {
				out = []string{"profile p (script running)"}
			}
			if n == at {
				load() // after this question's answer is taken
			}
			return out
		})
		switch at {
		case 1:
			if !got || !errors.Is(err, ErrInUse) {
				t.Fatalf("a load before the unlisting: got %v, removal %v; want it refused", got, err)
			}
			if a, ok := d.Active("alpha"); !ok || a != ref {
				t.Fatal("the build is not back as the active build")
			}
		case 2:
			if got || err != nil {
				t.Fatalf("a load after the unlisting: got %v, removal %v; want no build and the removal done", got, err)
			}
		}
	}
}

// A build folder that failed its check is not listed, and changes nothing
// an engine resolves: removing it is not removing the engine's last build,
// whether or not the engine has a listed build (r49 review, must-fix 1).
func TestRemoveBuild_AnUnlistedFolderIsNotTheLast(t *testing.T) {
	d := Open(t.TempDir())
	bad := filepath.Join(d.root, "alpha", "broken")
	os.MkdirAll(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "engine.json"), []byte("{not json"), 0o644)
	d.Rescan()
	ref := Ref{Engine: "alpha", Build: "broken"}
	if _, ok := d.Get(ref); ok || !d.OnDisk(ref) {
		t.Fatal("setup: the broken folder should be on disk and not listed")
	}
	var lasts []bool
	if _, _, err := d.RemoveBuild(ref, func(_ Ref, last bool) []string { lasts = append(lasts, last); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(lasts) != 1 || lasts[0] {
		t.Fatalf("inUse asked %v, want once with last false", lasts)
	}
	if d.OnDisk(ref) {
		t.Fatal("the folder is still there")
	}
}

// An engine's last build takes its labels with it: RemoveBuild's last-build
// path drops the label file and the engine's then empty .labels folder, and
// the same bytes imported again under the same name (so the same
// BuildDigest, which a left-behind file would still match) get no labels.
func TestRemoveBuild_TheLastBuildTakesItsLabels(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.EditLabels(ref, LabelEdit{Add: []string{"stable"}, Note: strp("good")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.labelsPath(ref)); err != nil {
		t.Fatalf("no label file to start with: %v", err)
	}
	if _, removedActive, err := d.RemoveBuild(ref, func(Ref, bool) []string { return nil }); err != nil || !removedActive {
		t.Fatalf("RemoveBuild: %v %v", removedActive, err)
	}
	if _, err := os.Stat(d.labelsPath(ref)); !os.IsNotExist(err) {
		t.Fatalf("the label file outlived the engine's last build: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(d.labelsPath(ref))); !os.IsNotExist(err) {
		t.Fatalf("the engine's .labels folder is left: %v", err)
	}
	ref2, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil || ref2 != ref {
		t.Fatalf("re-import: %v %v", ref2, err)
	}
	if l := d.Labels(ref2); len(l.Tags) != 0 || l.Note != "" {
		t.Fatalf("the re-imported build has the old labels: %+v", l)
	}
	if d2 := Open(d.root); len(d2.Labels(ref2).Tags) != 0 {
		t.Fatal("a reopened store finds the old labels")
	}
}

// The removal of an engine's last build when .active.json cannot be written
// (second-look S2): the removal stays done and says so (ErrActiveNotSaved,
// the choice dropped), and the engine imported again by a folder import
// (Dir.Import, which makes an engine's first build active) is made active.
func TestRemoveBuild_TheActiveChoiceNotSaved(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	// a directory where .active.json is: the write's rename onto it fails
	af := filepath.Join(d.root, activeFile)
	os.Remove(af)
	os.MkdirAll(filepath.Join(af, "x"), 0o755)
	_, removedActive, err := d.RemoveBuild(ref, func(Ref, bool) []string { return nil })
	if !errors.Is(err, ErrActiveNotSaved) || !removedActive {
		t.Fatalf("RemoveBuild with .active.json unwritable: %v %v, want ErrActiveNotSaved and the choice dropped", removedActive, err)
	}
	if _, ok := d.Get(ref); ok || d.OnDisk(ref) {
		t.Fatal("the build is still there")
	}
	if _, ok := d.Active("alpha"); ok {
		t.Fatal("alpha still has an active build")
	}
	os.RemoveAll(af)
	ref2, err := d.Import(programPkg(t, "alpha", "b2"))
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d.Active("alpha"); !ok || a != ref2 {
		t.Fatalf("the engine imported again is not active: %v %v", a, ok)
	}
}

// A store left by a crash between a last build's rename and the write of
// .active.json (second-look S2): the file names a build that is neither
// listed nor on disk. Opened again, that is no active build; a folder
// import (Dir.Import) of the engine makes its build active; the next write leaves such keys out, and keeps
// a choice naming a folder that is on disk but failed its check.
func TestOpen_AStoreLeftByACrashedRemoval(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	for _, e := range []string{"alpha", "beta"} {
		if _, err := d.Import(programPkg(t, e, "b1")); err != nil {
			t.Fatal(err)
		}
	}
	// the crash: alpha/b1's folder gone, .active.json not written; gamma
	// as well (an older such leftover), and delta's active build a folder
	// that fails its check
	os.RemoveAll(filepath.Join(root, "alpha"))
	bad := filepath.Join(root, "delta", "d1")
	os.MkdirAll(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "engine.json"), []byte("{not json"), 0o644)
	os.WriteFile(filepath.Join(root, activeFile), []byte(`{"active":{"alpha":"b1","beta":"b1","gamma":"g1","delta":"d1"}}`+"\n"), 0o644)

	d2 := Open(root)
	if _, ok := d2.Active("alpha"); ok {
		t.Fatal("alpha has an active build after the crash")
	}
	ref, err := d2.Import(programPkg(t, "alpha", "b2"))
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d2.Active("alpha"); !ok || a != ref {
		t.Fatalf("the import after the crash is not active: %v %v", a, ok)
	}
	b, _ := os.ReadFile(filepath.Join(root, activeFile))
	var doc activeDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"alpha": "b2", "beta": "b1", "delta": "d1"}
	if len(doc.Active) != len(want) {
		t.Fatalf(".active.json %v, want %v", doc.Active, want)
	}
	for k, v := range want {
		if doc.Active[k] != v {
			t.Fatalf(".active.json %v, want %v", doc.Active, want)
		}
	}
	if a, ok := Open(root).Active("beta"); !ok || a.Build != "b1" {
		t.Fatalf("beta after a reopen: %v %v", a, ok)
	}
}

// Release review S2: whether the engine left the store is read under the
// import lock. An import of the engine that waits on the lock while the
// last build goes lands after the answer, so the answer stays "removed";
// a stray file in the engine's folder is not a build.
func TestRemoveBuildResult_EngineRemovedUnderTheLock(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	next := programPkg(t, "alpha", "b2")
	var wg sync.WaitGroup
	asked := 0
	res, err := d.RemoveBuildResult(ref, func(Ref, bool) []string {
		if asked++; asked == 2 { // after the unlisting, under the lock
			wg.Add(1)
			go func() { defer wg.Done(); d.Import(next) }()
		}
		return nil
	})
	wg.Wait() // the import has landed
	if err != nil || !res.EngineRemoved || !res.DroppedActive {
		t.Fatalf("RemoveBuildResult: %+v %v, want the engine removed", res, err)
	}
	if !d.EngineOnDisk("alpha") {
		t.Fatal("the import after the removal did not land")
	}

	// a stray file in the engine's folder
	d2 := Open(t.TempDir())
	ref, err = d2.Import(programPkg(t, "beta", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(d2.root, "beta", "NOTES.txt"), []byte("x"), 0o644)
	res, err = d2.RemoveBuildResult(ref, func(Ref, bool) []string { return nil })
	if err != nil || !res.EngineRemoved {
		t.Fatalf("beside a stray file: %+v %v", res, err)
	}
}
