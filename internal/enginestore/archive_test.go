package enginestore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// packDir packs a package folder with Pack.
func packDir(t *testing.T, dir string, gz bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := Pack(dir, &buf, PackOptions{Gzip: gz}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarEntry is one hand-made archive entry.
type tarEntry struct {
	name string
	body string
	typ  byte
	link string
}

func rawTar(t *testing.T, ents ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range ents {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644, Linkname: e.link, Format: tar.FormatPAX}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	return buf.Bytes()
}

// tarOfDir is a tar of every file under dir, named prefix+relative path.
func tarOfDir(t *testing.T, dir, prefix string, extra ...tarEntry) []byte {
	t.Helper()
	var ents []tarEntry
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b, _ := os.ReadFile(p)
		ents = append(ents, tarEntry{name: prefix + filepath.ToSlash(rel), body: string(b)})
		return nil
	})
	return rawTar(t, append(ents, extra...)...)
}

func importBytes(d *Dir, b []byte, o ImportOptions) (ImportResult, error) {
	return d.ImportArchive(context.Background(), bytes.NewReader(b), o)
}

// assertClean: no staging folder and no build folder of engine is left.
func assertClean(t *testing.T, root, engine string) {
	t.Helper()
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("staging left behind: %s", e.Name())
		}
		if e.Name() == engine {
			t.Fatalf("a folder for %s was made", engine)
		}
	}
}

func TestImportArchiveNewBuildIsServedNotActivated(t *testing.T) {
	for _, gz := range []bool{false, true} {
		t.Run(fmt.Sprint("gzip=", gz), func(t *testing.T) {
			root := t.TempDir()
			d := Open(root)
			arc := packDir(t, programPkg(t, "alpha", "b1"), gz)
			res, err := importBytes(d, arc, ImportOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Created || res.Unchanged || res.Ref != (Ref{"alpha", "b1"}) || res.Files != 5 || res.Archive != int64(len(arc)) ||
				len(res.SHA256) != 64 || strings.Join(res.Platforms, ",") != "linux-x86_64-cuda" || strings.Join(res.Tools, ",") != "linux-x86_64" {
				t.Fatalf("result %#v", res)
			}
			if _, ok := d.Get(res.Ref); !ok {
				t.Fatal("not listed at once")
			}
			if _, ok := d.Active("alpha"); ok {
				t.Fatal("an archive import made the build active")
			}
			rc, _, err := d.Open(res.Ref, "linux-x86_64-cuda", "engine-server")
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			if string(b) != "server-binary-b1" {
				t.Fatalf("served %q", b)
			}
			if runtime.GOOS != "windows" {
				fi, _ := os.Stat(filepath.Join(root, "alpha", "b1", "linux-x86_64-cuda", "engine-server"))
				if fi.Mode().Perm() != 0o755 {
					t.Fatalf("mode %v", fi.Mode())
				}
			}
			if _, err := os.Stat(d.stampPath(res.Ref)); err != nil {
				t.Fatalf("no verification stamp: %v", err)
			}
			// the same archive again: 200-like, nothing written
			again, err := importBytes(d, arc, ImportOptions{})
			if err != nil || !again.Unchanged || again.Created {
				t.Fatalf("same archive again: %+v %v", again, err)
			}
			// other content under the same name
			other := programPkg(t, "alpha", "b1")
			put(t, other, "linux-x86_64-cuda/engine-server", []byte("changed"))
			m, _ := GenerateManifest(other, ManifestOptions{})
			put(t, other, "engine.json", m)
			if _, err := importBytes(d, packDir(t, other, gz), ImportOptions{}); !errors.Is(err, ErrExists) {
				t.Fatalf("other content: %v", err)
			}
			// a reopen trusts the stamps: nothing hashed
			before := hashedFiles.Load()
			if l := Open(root).List(); len(l) != 1 {
				t.Fatalf("reopen %v", l)
			}
			if n := hashedFiles.Load() - before; n != 0 {
				t.Fatalf("reopen hashed %d files", n)
			}
			assertClean(t, root, "none")
		})
	}
}

func TestImportArchiveInsideOneTopFolder(t *testing.T) {
	d := Open(t.TempDir())
	res, err := importBytes(d, tarOfDir(t, programPkg(t, "alpha", "b1"), "./alpha-b1/"), ImportOptions{})
	if err != nil || !res.Created {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestImportArchiveRefusesUnsafeEntries(t *testing.T) {
	src := programPkg(t, "alpha", "b1")
	cases := map[string]struct {
		extra []tarEntry
		want  error
	}{
		"absolute":      {[]tarEntry{{name: "/etc/passwd", body: "x"}}, ErrUnsafeArchive},
		"dotdot":        {[]tarEntry{{name: "linux-x86_64-cuda/../../evil", body: "x"}}, ErrUnsafeArchive},
		"backslash":     {[]tarEntry{{name: `linux-x86_64-cuda\evil`, body: "x"}}, ErrUnsafeArchive},
		"symlink":       {[]tarEntry{{name: "linux-x86_64-cuda/lib.so", typ: tar.TypeSymlink, link: "/etc/shadow"}}, ErrUnsafeArchive},
		"hardlink":      {[]tarEntry{{name: "linux-x86_64-cuda/lib.so", typ: tar.TypeLink, link: "linux-x86_64-cuda/engine-server"}}, ErrUnsafeArchive},
		"device":        {[]tarEntry{{name: "linux-x86_64-cuda/dev", typ: tar.TypeChar}}, ErrUnsafeArchive},
		"fifo":          {[]tarEntry{{name: "linux-x86_64-cuda/fifo", typ: tar.TypeFifo}}, ErrUnsafeArchive},
		"duplicate":     {[]tarEntry{{name: "linux-x86_64-cuda/engine-server", body: "again"}}, ErrUnsafeArchive},
		"file over dir": {[]tarEntry{{name: "linux-x86_64-cuda/bin", body: "x"}}, ErrUnsafeArchive},
		"unlisted":      {[]tarEntry{{name: "linux-x86_64-cuda/extra", body: "x"}}, ErrInvalid},
		"control char":  {[]tarEntry{{name: "linux-x86_64-cuda/a\x01b", body: "x"}}, ErrUnsafeArchive},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			d := Open(root)
			_, err := importBytes(d, tarOfDir(t, src, "", c.extra...), ImportOptions{})
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			assertClean(t, root, "alpha")
			if _, err := os.Stat(filepath.Join(filepath.Dir(root), "evil")); err == nil {
				t.Fatal("wrote outside the store")
			}
		})
	}
	t.Run("sha mismatch", func(t *testing.T) {
		root := t.TempDir()
		bad := programPkg(t, "alpha", "b1")
		put(t, bad, "linux-x86_64-cuda/engine-server", []byte("server-binary-XX")) // same size, other bytes
		if _, err := importBytes(Open(root), tarOfDir(t, bad, ""), ImportOptions{}); !errors.Is(err, ErrVerify) {
			t.Fatalf("%v", err)
		}
		assertClean(t, root, "alpha")
	})
	t.Run("not a tar", func(t *testing.T) {
		root := t.TempDir()
		if _, err := importBytes(Open(root), []byte("PK\x03\x04 a zip file"), ImportOptions{}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}
		assertClean(t, root, "alpha")
	})
	t.Run("no engine.json", func(t *testing.T) {
		root := t.TempDir()
		if _, err := importBytes(Open(root), rawTar(t, tarEntry{name: "x/y", body: "z"}), ImportOptions{}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}
		assertClean(t, root, "alpha")
	})
}

func TestImportArchiveLimits(t *testing.T) {
	arc := packDir(t, programPkg(t, "alpha", "b1"), false)
	for name, lim := range map[string]Limits{
		"files":      {MaxFiles: 3},
		"one file":   {MaxFileBytes: 10},
		"total":      {MaxBytes: 30},
		"gzip total": {MaxBytes: 30},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			b := arc
			if name == "gzip total" {
				b = packDir(t, programPkg(t, "alpha", "b1"), true)
			}
			if _, err := importBytes(Open(root), b, ImportOptions{Limits: lim}); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("%v", err)
			}
			assertClean(t, root, "alpha")
		})
	}
	t.Run("folders", func(t *testing.T) {
		root := t.TempDir()
		var ents []tarEntry
		for i := 0; i < 20; i++ {
			ents = append(ents, tarEntry{name: fmt.Sprintf("d%d/", i), typ: tar.TypeDir})
		}
		if _, err := importBytes(Open(root), rawTar(t, ents...), ImportOptions{Limits: Limits{MaxFiles: 10}}); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("%v", err)
		}
		assertClean(t, root, "alpha")
	})
	t.Run("archive bytes", func(t *testing.T) {
		root := t.TempDir()
		// trailing junk after the tar's end counts against the archive cap
		lim := Limits{MaxBytes: 100, MaxFiles: 10}
		junk := append(append([]byte(nil), arc...), bytes.Repeat([]byte{0}, int(lim.ArchiveCap()))...)
		if _, err := importBytes(Open(root), junk, ImportOptions{Limits: lim}); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("%v", err)
		}
		assertClean(t, root, "alpha")
	})
	if d := (Limits{}).WithDefaults(); d.MaxBytes < 2<<30 || d.MaxFileBytes < 2<<30 {
		t.Fatalf("defaults do not admit a 2 GB build: %+v", d)
	}
}

// failingReader gives n bytes of b, then an error.
type failingReader struct {
	b   []byte
	n   int
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, f.err
	}
	k := copy(p, f.b[:min(len(f.b), f.n)])
	f.b, f.n = f.b[k:], f.n-k
	return k, nil
}

func TestImportArchiveAbortedLeavesNothing(t *testing.T) {
	arc := packDir(t, programPkg(t, "alpha", "b1"), false)
	root := t.TempDir()
	d := Open(root)
	_, err := d.ImportArchive(context.Background(), &failingReader{b: arc, n: 1500, err: errors.New("connection reset")}, ImportOptions{})
	if err == nil {
		t.Fatal("no error")
	}
	assertClean(t, root, "alpha")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.ImportArchive(ctx, bytes.NewReader(arc), ImportOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	assertClean(t, root, "alpha")
	if len(d.List()) != 0 {
		t.Fatal("listed")
	}
}

func TestStaleStagingSweptAtOpenButNotWhileLive(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, stagingPrefix+"old", "x"), 0o755)
	Open(root)
	if _, err := os.Stat(filepath.Join(root, stagingPrefix+"old")); err == nil {
		t.Fatal("a stale staging folder survived the open")
	}
	// an import under way while a rescan runs keeps its staging folder
	d := Open(root)
	arc := packDir(t, programPkg(t, "alpha", "b1"), false)
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := d.ImportArchive(context.Background(), pr, ImportOptions{})
		done <- err
	}()
	pw.Write(arc[:2048])
	d.Rescan()
	pw.Write(arc[2048:])
	pw.Close()
	if err := <-done; err != nil {
		t.Fatalf("import across a rescan: %v", err)
	}
	if _, ok := d.Get(Ref{"alpha", "b1"}); !ok {
		t.Fatal("not listed")
	}
}

func TestConcurrentImportsOfOneBuild(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	a := packDir(t, programPkg(t, "alpha", "b1"), false)
	other := programPkg(t, "alpha", "b1")
	put(t, other, "linux-x86_64-cuda/engine-server", []byte("the other one"))
	m, _ := GenerateManifest(other, ManifestOptions{})
	put(t, other, "engine.json", m)
	b := packDir(t, other, false)
	for round := 0; round < 5; round++ {
		os.RemoveAll(filepath.Join(root, "alpha"))
		d.Rescan()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, arc := range [][]byte{a, b} {
			wg.Add(1)
			go func(i int, arc []byte) {
				defer wg.Done()
				_, errs[i] = importBytes(d, arc, ImportOptions{})
			}(i, arc)
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrBusy), errors.Is(err, ErrExists), errors.Is(err, ErrImportRunning):
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if ok != 1 {
			t.Fatalf("round %d: %d imports won: %v", round, ok, errs)
		}
		assertClean(t, root, "none")
	}
}

// onePlatform is a package of engine alpha, build b1, with one platform.
func onePlatform(t *testing.T, plat, content string, lib bool) string {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, plat+"/server", []byte(content))
	put(t, dir, plat+"/libggml.so", []byte(content+"-lib"))
	if lib {
		put(t, dir, "lib/plan.star", []byte("x = 1\n"))
	}
	m, err := GenerateManifest(dir, ManifestOptions{Engine: "alpha", Build: "b1", Exec: []string{"server", "*.so"}})
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "engine.json", m)
	return dir
}

func TestMergeAddsPlatformAndLeavesFilesUntouched(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	if _, err := importBytes(d, packDir(t, onePlatform(t, "linux-amd64-vulkan", "vk", true), true), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	ref := Ref{"alpha", "b1"}
	if err := d.SetActive(ref); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(root, "alpha", "b1", "linux-amd64-vulkan", "server")
	oldInfo, _ := os.Stat(oldPath)

	// without merge: refused
	cuda := packDir(t, onePlatform(t, "linux-amd64-cuda", "cu", false), true)
	if _, err := importBytes(d, cuda, ImportOptions{}); !errors.Is(err, ErrExists) {
		t.Fatalf("without merge: %v", err)
	}
	res, err := importBytes(d, cuda, ImportOptions{Merge: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Created || res.Unchanged || strings.Join(res.Added, ",") != "linux-amd64-cuda" || strings.Join(res.Platforms, ",") != "linux-amd64-cuda,linux-amd64-vulkan" {
		t.Fatalf("result %#v", res)
	}
	p, _ := d.Get(ref)
	if len(p.Platforms) != 2 || string(p.Lib["plan.star"]) != "x = 1\n" {
		t.Fatalf("merged package %+v", p)
	}
	if a, _ := d.Active("alpha"); a != ref {
		t.Fatal("the active build changed")
	}
	for plat, want := range map[string]string{"linux-amd64-vulkan": "vk", "linux-amd64-cuda": "cu"} {
		rc, _, err := d.Open(ref, plat, "server")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		if string(b) != want {
			t.Fatalf("%s served %q", plat, b)
		}
	}
	newInfo, _ := os.Stat(oldPath)
	if !os.SameFile(oldInfo, newInfo) || !newInfo.ModTime().Equal(oldInfo.ModTime()) {
		t.Fatal("the existing file was rewritten, not kept")
	}
	// the same merge again: unchanged
	if res, err := importBytes(d, cuda, ImportOptions{Merge: true}); err != nil || !res.Unchanged {
		t.Fatalf("again: %+v %v", res, err)
	}
	// a platform the build has, with other files: refused
	if _, err := importBytes(d, packDir(t, onePlatform(t, "linux-amd64-cuda", "CU2", false), true), ImportOptions{Merge: true}); !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("changed platform: %v", err)
	}
	// another lib: refused
	vk2 := onePlatform(t, "linux-arm64-vulkan", "arm", false)
	put(t, vk2, "lib/plan.star", []byte("x = 2\n"))
	m, _ := GenerateManifest(vk2, ManifestOptions{})
	put(t, vk2, "engine.json", m)
	if _, err := importBytes(d, packDir(t, vk2, false), ImportOptions{Merge: true}); !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("changed lib: %v", err)
	}
	assertClean(t, root, "none")
	// a reopen verifies the merged build from its stamp
	before := hashedFiles.Load()
	d2 := Open(root)
	if p, ok := d2.Get(ref); !ok || len(p.Platforms) != 2 || len(d2.Problems()) != 0 {
		t.Fatalf("reopen: %+v %v", p, d2.Problems())
	}
	if n := hashedFiles.Load() - before; n != 0 {
		t.Fatalf("reopen hashed %d files", n)
	}
	// merge onto a build that is not there is a plain import
	if res, err := importBytes(d, packDir(t, onePlatformOf(t, "beta"), false), ImportOptions{Merge: true}); err != nil || !res.Created {
		t.Fatalf("merge onto nothing: %+v %v", res, err)
	}
}

func onePlatformOf(t *testing.T, engine string) string {
	dir := t.TempDir()
	put(t, dir, "linux-amd64-cpu/server", []byte("s"))
	m, err := GenerateManifest(dir, ManifestOptions{Engine: engine, Build: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "engine.json", m)
	return dir
}

func TestMergeRefusesContainer(t *testing.T) {
	d := Open(t.TempDir())
	if _, err := d.Import(containerPkg(t, "alpha", "b1", testImage)); err != nil {
		t.Fatal(err)
	}
	if _, err := importBytes(d, packDir(t, onePlatform(t, "linux-amd64-cuda", "cu", false), false), ImportOptions{Merge: true}); !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("%v", err)
	}
}

func TestRemove(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	r1, _ := d.Import(programPkg(t, "alpha", "b1")) // the first build: active
	r2, _ := d.Import(programPkg(t, "alpha", "b2"))
	if _, _, err := d.Remove(r1, nil); !errors.Is(err, ErrActive) {
		t.Fatalf("active: %v", err)
	}
	calls := 0
	uses, _, err := d.Remove(r2, func(r Ref) []string { calls++; return []string{"profile toy (loaded)"} })
	if !errors.Is(err, ErrInUse) || len(uses) != 1 || calls != 1 {
		t.Fatalf("in use: %v %v", uses, err)
	}
	if _, ok := d.Get(r2); !ok {
		t.Fatal("refused removal unlisted the build")
	}
	// in use only once the build is unlisted (a plan picked it meanwhile)
	calls = 0
	if _, _, err := d.Remove(r2, func(r Ref) []string {
		calls++
		if calls == 2 {
			return []string{"plan of profile x"}
		}
		return nil
	}); !errors.Is(err, ErrInUse) {
		t.Fatalf("second check: %v", err)
	}
	if _, ok := d.Get(r2); !ok {
		t.Fatal("not listed again after the second check refused")
	}
	if _, _, err := d.Remove(r2, func(Ref) []string { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Get(r2); ok {
		t.Fatal("still listed")
	}
	if _, err := os.Stat(filepath.Join(root, "alpha", "b2")); err == nil {
		t.Fatal("folder still there")
	}
	if _, err := os.Stat(d.stampPath(r2)); err == nil {
		t.Fatal("stamp still there")
	}
	if _, _, err := d.Remove(r2, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("again: %v", err)
	}
	// a broken build on disk can be removed, and its dangling active choice goes
	put(t, filepath.Join(root, "alpha", "b1"), "linux-x86_64-cuda/unlisted", []byte("x"))
	d.Rescan()
	if _, ok := d.Get(r1); ok || len(d.Problems()) == 0 {
		t.Fatal("the broken build is listed")
	}
	_, dropped, err := d.Remove(r1, nil)
	if err != nil || !dropped {
		t.Fatalf("broken: %v %v", dropped, err)
	}
	if len(d.Problems()) != 0 {
		t.Fatalf("problems stay: %v", d.Problems())
	}
	if _, err := os.Stat(filepath.Join(root, "alpha")); err == nil {
		t.Fatal("the empty engine folder stays")
	}
	assertClean(t, root, "alpha")
}

func TestImportKeepsTheDiskReserve(t *testing.T) {
	root := t.TempDir()
	d := Open(root)
	arc := packDir(t, programPkg(t, "alpha", "b1"), false)
	free := uint64(1<<30 + 20) // the next file of more than 20 bytes would cut into the reserve
	_, err := importBytes(d, arc, ImportOptions{FreeBytes: func() (uint64, bool) { return free, true }})
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("%v", err)
	}
	assertClean(t, root, "alpha")
	// unknown free space: not checked
	if _, err := importBytes(d, arc, ImportOptions{FreeBytes: func() (uint64, bool) { return 0, false }}); err != nil {
		t.Fatal(err)
	}
}

func TestNoSpaceIsRecognised(t *testing.T) {
	if !errors.Is(diskErr(&os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}), ErrNoSpace) {
		t.Fatal("ENOSPC is not ErrNoSpace")
	}
	if !errors.Is(entryErr("x", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}), ErrNoSpace) {
		t.Fatal("entry ENOSPC")
	}
	if errors.Is(diskErr(errors.New("other")), ErrNoSpace) {
		t.Fatal("other error is ErrNoSpace")
	}
}

func TestGenerateManifestAndPack(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "linux-amd64-vulkan/sd-server", []byte("server"))
	put(t, dir, "linux-amd64-vulkan/libggml.so.1.3.0", []byte("lib"))
	put(t, dir, "linux-amd64-vulkan/LICENSE", []byte("text"))
	put(t, dir, "tools/linux-x86_64/info", []byte("tool"))
	put(t, dir, "lib/plan.star", []byte("y = 1\n"))
	if _, err := GenerateManifest(dir, ManifestOptions{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no names: %v", err)
	}
	m, err := GenerateManifest(dir, ManifestOptions{Engine: "sdcpp", Build: "75c49f8", Exec: []string{"sd-server", "*.so*"}})
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "engine.json", m)
	pkg, err := loadPackage(dir)
	if err != nil {
		t.Fatalf("the store refuses the generated manifest: %v\n%s", err, m)
	}
	modes := map[string]string{}
	for _, f := range pkg.Platforms["linux-amd64-vulkan"] {
		modes[f.Path] = f.Mode
	}
	if modes["sd-server"] != "0755" || modes["libggml.so.1.3.0"] != "0755" || (runtime.GOOS == "windows" && modes["LICENSE"] != "0644") {
		t.Fatalf("modes %v", modes)
	}
	// a refresh keeps names and modes from the old engine.json
	put(t, dir, "linux-amd64-vulkan/LICENSE", []byte("longer text"))
	m2, err := GenerateManifest(dir, ManifestOptions{})
	if err != nil || !strings.Contains(string(m2), `"sdcpp"`) || bytes.Equal(m, m2) {
		t.Fatalf("refresh: %v\n%s", err, m2)
	}
	// pack refuses a stale manifest, then takes the refreshed one
	var buf bytes.Buffer
	if _, err := Pack(dir, &buf, PackOptions{}); !errors.Is(err, ErrVerify) {
		t.Fatalf("stale manifest: %v", err)
	}
	put(t, dir, "engine.json", m2)
	put(t, dir, "linux-amd64-vulkan/stray", []byte("x"))
	if _, err := Pack(dir, &buf, PackOptions{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unlisted file: %v", err)
	}
	os.Remove(filepath.Join(dir, "linux-amd64-vulkan", "stray"))
	var a, b bytes.Buffer
	res, err := Pack(dir, &a, PackOptions{Gzip: true})
	if err != nil || res.Files != 5 || res.Ref != (Ref{"sdcpp", "75c49f8"}) {
		t.Fatalf("pack: %+v %v", res, err)
	}
	Pack(dir, &b, PackOptions{Gzip: true})
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("packing twice gave two archives")
	}
	zr, _ := gzip.NewReader(bytes.NewReader(a.Bytes()))
	tr := tar.NewReader(zr)
	h, _ := tr.Next()
	if h.Name != "engine.json" {
		t.Fatalf("first entry %s", h.Name)
	}
	if _, err := importBytes(Open(t.TempDir()), a.Bytes(), ImportOptions{}); err != nil {
		t.Fatalf("the store refuses the packed archive: %v", err)
	}
	// a stray file at the top is refused by the generator
	put(t, dir, "README", []byte("x"))
	if _, err := GenerateManifest(dir, ManifestOptions{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("top file: %v", err)
	}
}

func TestPackFollowLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	dir := t.TempDir()
	put(t, dir, "linux-amd64-cuda/libggml.so.1.3.0", []byte("lib"))
	if err := os.Symlink("libggml.so.1.3.0", filepath.Join(dir, "linux-amd64-cuda", "libggml.so.1")); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateManifest(dir, ManifestOptions{Engine: "e", Build: "b"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "follow-links") {
		t.Fatalf("link without follow: %v", err)
	}
	m, err := GenerateManifest(dir, ManifestOptions{Engine: "e", Build: "b", FollowLinks: true})
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "engine.json", m)
	var buf bytes.Buffer
	if _, err := Pack(dir, &buf, PackOptions{}); err == nil {
		t.Fatal("pack took a link without --follow-links")
	}
	buf.Reset()
	if _, err := Pack(dir, &buf, PackOptions{FollowLinks: true}); err != nil {
		t.Fatal(err)
	}
	d := Open(t.TempDir())
	if _, err := importBytes(d, buf.Bytes(), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	rc, _, err := d.Open(Ref{"e", "b"}, "linux-amd64-cuda", "libggml.so.1")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "lib" {
		t.Fatalf("%q", got)
	}
}
