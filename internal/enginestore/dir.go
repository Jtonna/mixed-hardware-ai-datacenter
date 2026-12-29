package enginestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	activeFile    = ".active.json" // starts with a dot: never a valid engine name
	stagingPrefix = ".staging-"
	// storeDirMode is the store's folder and each engine's: other users
	// (a role on the scheduler's machine) may pass through to a build
	// folder but not list them; storePrivateMode the store's own
	// bookkeeping folders (.labels, .verified). Build folders are 0700.
	storeDirMode     = 0o711
	storePrivateMode = 0o700
)

// Dir is the on-disk Store: <root>/<engine>/<build>/engine.json and files.
type Dir struct {
	root string

	importMu sync.Mutex // one import or rescan at a time
	// uploadMu: one archive import at a time, from its first byte to its
	// end (ImportArchive), so the free-space reserve each import checks is
	// not raced past by a second import writing at the same time.
	uploadMu sync.Mutex

	mu       sync.RWMutex
	pkgs     map[Ref]Package
	digests  map[Ref]Digests   // of pkgs, written with them (digestcache.go)
	active   map[string]string // engine -> build, as stored
	problems []Problem

	vmu      sync.Mutex
	verified map[string]verifiedStamp // disk path -> what was last hashed

	labelMu sync.Mutex // one label edit at a time (labels.go)

	// smu guards the staging folders of imports under way (a rescan does
	// not sweep them) and the builds being imported (archive.go claim).
	smu    sync.Mutex
	stages map[string]bool
	claims map[Ref]bool
}

type verifiedStamp struct {
	size int64
	mod  time.Time
	sha  string
}

var _ Store = (*Dir)(nil)

// Open loads the store at root, verifying every package; a file whose size
// and modification time match the stamp of an earlier full check is not
// hashed again (stamp.go), so a start does not read the whole store. A missing or empty directory is normal and
// gives an empty store; a package that cannot be loaded is skipped and listed
// by Problems. Open never fails: with root "" the store is empty and refuses imports.
func Open(root string) *Dir {
	d := &Dir{root: root, pkgs: map[Ref]Package{}, digests: map[Ref]Digests{}, active: map[string]string{}, verified: map[string]verifiedStamp{},
		stages: map[string]bool{}, claims: map[Ref]bool{}}
	d.Rescan()
	return d
}

// Root is the store directory ("" when none is configured).
func (d *Dir) Root() string { return d.root }

// Rescan reads the store again from disk, verifying every package (a file
// unchanged since its last full check is trusted by its stamp, stamp.go), and
// returns the problems found. Readers see either the old or the new state.
func (d *Dir) Rescan() []Problem {
	d.importMu.Lock()
	defer d.importMu.Unlock()
	pkgs, problems := d.scan()
	active, aerr := d.readActive()
	if aerr != nil {
		problems = append(problems, Problem{Path: activeFile, Reason: aerr.Error()})
	}
	d.swap(pkgs, digestsOfAll(pkgs), active, problems)
	return append([]Problem(nil), problems...)
}

func (d *Dir) swap(pkgs map[Ref]Package, digests map[Ref]Digests, active map[string]string, problems []Problem) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pkgs, d.digests, d.active, d.problems = pkgs, digests, active, problems
}

// Staging folders and what a scan does with each (settleStaging). A
// folder is live while the operation that named it runs; a scan never
// touches a live one. Only a merge aside is ever put back, and only a
// whole one: every deletion of a folder that holds a build first renames
// it to a removal's trash name in one step (discardBuild), so a deletion
// that fails or stops half way never leaves a half build under the aside
// prefix.
//
//	folder                 | how it is left behind                           | <engine>/<build> | scan
//	-----------------------+-------------------------------------------------+------------------+--------------------------
//	.staging-<hex>         | an import or merge stopped, or an exchange's    | any              | removed
//	                       | old copy was not removed yet                    |                  |
//	.staging-aside-<hex>   | a merge's two-rename swap stopped between its   | missing          | put back (restoreAside)
//	                       | renames: a crash, or both renames failing       |                  |
//	.staging-aside-<hex>   | the swap finished, the old copy was not         | present          | renamed to trash, removed
//	                       | discarded yet (a crash, a failed rename)        |                  |
//	.staging-aside-<hex>   | two or more asides of one build (stores from    | missing          | the most complete one
//	  (several, one build) | before mergeInto discarded earlier asides: a    |                  | put back (pickAside),
//	                       | failed discard, then a swap that stopped)       |                  | the others removed
//	.staging-aside-<hex>   | engine.json unreadable or naming no build       | any              | removed
//	.staging-removed-<hex> | a removal, or the discarding of an aside,       | any              | removed, never put back
//	                       | stopped half way                                |                  |
//
// A build removed on purpose cannot come back: Remove discards every aside
// that names the build (removeAsidesOf) before it renames the build's own
// folder to trash, so in whatever window a removal stops, no aside names a
// build that is gone. A merge discards every earlier aside of its build
// before it starts (mergeInto), so a store keeps at most one aside per
// build; the several-asides row is for stores written before that. Until
// the next scan, a build whose swap left it aside is listed with no
// folder: imports, merges and removals of it are refused with
// ErrStoreChanged (rescan first).

// settleStaging handles the staging folders among entries that are not
// live (the table above): per build, one merge aside is put back when the
// build's folder is missing (pickAside chooses it); every other staging
// folder is removed, an aside by way of a trash name. It reports whether
// it put anything back.
func (d *Dir) settleStaging(entries []os.DirEntry) (restored bool) {
	best := map[Ref]asideFolder{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, stagingPrefix) || d.liveStage(name) {
			continue
		}
		dir := filepath.Join(d.root, name)
		if !strings.HasPrefix(name, stagingPrefix+asidePrefix) {
			removeTree(dir) // an import, merge or removal that never finished
			continue
		}
		a, ok := readAside(dir)
		if !ok {
			removeTree(dir) // cannot be put back: it names no build
			continue
		}
		if cur, ok := best[a.ref]; ok {
			keep, drop := pickAside(cur, a)
			d.discardBuild(drop.dir)
			a = keep
		}
		best[a.ref] = a
	}
	refs := make([]Ref, 0, len(best))
	for r := range best {
		refs = append(refs, r)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].String() < refs[j].String() })
	for _, r := range refs {
		if d.restoreAside(best[r].dir, r) {
			restored = true
			continue
		}
		d.discardBuild(best[r].dir)
	}
	return restored
}

// asideFolder is an aside and what its engine.json says.
type asideFolder struct {
	dir   string
	ref   Ref
	parts int       // platforms + tools platforms it lists
	made  time.Time // its engine.json's modification time
}

func readAside(dir string) (asideFolder, bool) {
	p := filepath.Join(dir, ManifestName)
	b, err := readLimited(p, maxManifestBytes)
	if err != nil {
		return asideFolder{}, false
	}
	m, err := parseManifest(b)
	if err != nil || !ValidName(m.Engine) || !ValidName(m.Build) {
		return asideFolder{}, false
	}
	a := asideFolder{dir: dir, ref: Ref{m.Engine, m.Build}, parts: len(m.Platforms) + len(m.Tools)}
	if fi, err := os.Stat(p); err == nil {
		a.made = fi.ModTime()
	}
	return a, true
}

// pickAside chooses which of two asides of one build to put back: the one
// whose engine.json lists more platforms and tools platforms; on a tie the
// one whose engine.json was written later; then the greater name, so the
// choice never depends on the order the directory lists them in. Why by
// the manifest: a merge only adds, so every later state of a build lists
// everything an earlier one did and more; the aside of the latest swap is
// the most complete, and putting back any other loses platforms. (The
// folders' own times do not tell: a rename does not change them.)
func pickAside(a, b asideFolder) (keep, drop asideFolder) {
	switch {
	case a.parts != b.parts:
		if a.parts > b.parts {
			return a, b
		}
		return b, a
	case !a.made.Equal(b.made):
		if a.made.After(b.made) {
			return a, b
		}
		return b, a
	case a.dir > b.dir:
		return a, b
	}
	return b, a
}

// asideRef is the build an aside holds, by its engine.json.
func asideRef(dir string) (Ref, bool) {
	a, ok := readAside(dir)
	return a.ref, ok
}

// restoreAside puts the aside dir back as ref when ref's folder is missing
// (the swap stopped between its two renames) and reports whether it did.
// The restored build is verified as any other by the scan that follows.
func (d *Dir) restoreAside(dir string, ref Ref) bool {
	final := d.pkgRoot(ref)
	if _, err := os.Lstat(final); !errors.Is(err, fs.ErrNotExist) {
		return false // the build is in place (the swap finished): the aside is the old copy
	}
	if err := os.MkdirAll(filepath.Dir(final), storeDirMode); err != nil {
		return false
	}
	return os.Rename(dir, final) == nil
}

// discardBuild deletes a folder that holds a build (an aside) by renaming
// it to a removal's trash name first, in one step, and reports whether the
// rename worked. If it did not, the folder is left whole.
func (d *Dir) discardBuild(dir string) bool {
	trash, err := d.trashName()
	if err != nil {
		return false
	}
	defer d.dropStage(trash)
	return discardRename(dir, trash) == nil
}

// removeAsidesOf discards every aside that is not live and names ref.
func (d *Dir) removeAsidesOf(ref Ref) error {
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, stagingPrefix+asidePrefix) || d.liveStage(name) {
			continue
		}
		dir := filepath.Join(d.root, name)
		if r, ok := asideRef(dir); ok && r == ref && !d.discardBuild(dir) {
			return fmt.Errorf("an earlier copy of %s is left at %s and could not be removed", ref, name)
		}
	}
	return nil
}

func (d *Dir) scan() (map[Ref]Package, []Problem) {
	pkgs := map[Ref]Package{}
	var problems []Problem
	if d.root == "" {
		return pkgs, nil
	}
	engines, err := os.ReadDir(d.root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			problems = append(problems, Problem{Path: ".", Reason: err.Error()})
		}
		return pkgs, problems
	}
	// staging folders first: a build a merge's swap left aside is put back
	// (and then read with the others), any other leftover removed
	if d.settleStaging(engines) {
		if engines, err = os.ReadDir(d.root); err != nil {
			return pkgs, append(problems, Problem{Path: ".", Reason: err.Error()})
		}
	}
	for _, e := range engines {
		name := e.Name()
		if strings.HasPrefix(name, stagingPrefix) {
			continue
		}
		if !e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		if !ValidName(name) {
			problems = append(problems, Problem{Path: name, Reason: "not a valid engine name"})
			continue
		}
		builds, err := os.ReadDir(filepath.Join(d.root, name))
		if err != nil {
			problems = append(problems, Problem{Engine: name, Path: name, Reason: err.Error()})
			continue
		}
		for _, b := range builds {
			if !b.IsDir() || strings.HasPrefix(b.Name(), ".") {
				continue
			}
			rel := name + "/" + b.Name()
			fail := func(reason string) {
				problems = append(problems, Problem{Engine: name, Build: b.Name(), Path: rel, Reason: reason})
			}
			if !ValidName(b.Name()) {
				fail("not a valid build name")
				continue
			}
			folder := Ref{name, b.Name()}
			prior := func(ref Ref, manifestSHA string) map[string]stampItem {
				if ref != folder {
					return nil // refused below; never trust another folder's stamp
				}
				return d.readStamp(ref, manifestSHA)
			}
			pkg, manifestSHA, stamps, err := loadPackageStamped(filepath.Join(d.root, name, b.Name()), prior)
			if err != nil {
				d.removeStamp(folder)
				fail(err.Error())
				continue
			}
			if pkg.Engine != name || pkg.Build != b.Name() {
				fail(fmt.Sprintf("engine.json names %s, the folder is %s", pkg.Ref, rel))
				continue
			}
			if !maps.Equal(stamps, d.readStamp(pkg.Ref, manifestSHA)) {
				_ = d.writeStamp(pkg.Ref, manifestSHA, stamps) // best effort (stamp.go)
			}
			d.seedStamps(pkg.Ref, stamps)
			pkgs[pkg.Ref] = pkg
		}
	}
	return pkgs, problems
}

// Problems lists what the last scan skipped, with the reasons.
func (d *Dir) Problems() []Problem {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return append([]Problem(nil), d.problems...)
}

func (d *Dir) List() []Package {
	out := d.snapshot()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Engine != out[j].Engine {
			return out[i].Engine < out[j].Engine
		}
		return out[i].Build < out[j].Build
	})
	return out
}

func (d *Dir) snapshot() []Package {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]Package, 0, len(d.pkgs))
	for _, p := range d.pkgs {
		out = append(out, clonePackage(p))
	}
	return out
}

func (d *Dir) Get(ref Ref) (Package, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p, ok := d.pkgs[ref]
	if !ok {
		return Package{}, false
	}
	return clonePackage(p), true
}

func (d *Dir) Active(engine string) (Ref, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	b, ok := d.active[engine]
	if !ok {
		return Ref{}, false
	}
	ref := Ref{engine, b}
	if _, ok := d.pkgs[ref]; !ok {
		return Ref{}, false
	}
	return ref, true
}

func (d *Dir) SetActive(ref Ref) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.setActiveLocked(ref)
}

func (d *Dir) setActiveLocked(ref Ref) error {
	if _, ok := d.pkgs[ref]; !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	next := make(map[string]string, len(d.active)+1)
	for k, v := range d.active {
		if !d.danglingLocked(k, v) { // cleaned on this write
			next[k] = v
		}
	}
	next[ref.Engine] = ref.Build
	if err := d.writeActive(next); err != nil {
		return err
	}
	d.active = next
	return nil
}

// danglingLocked reports whether the stored active choice engine: build
// names a build that is neither listed nor on disk: one whose removal
// stopped before .active.json was written (a crash between the folder's
// rename and the write, or a write that failed). Such a choice is no
// choice: Active reports none, a folder import (Import, publish) of the
// engine makes its first build active as for an engine without a choice,
// and the next write of .active.json leaves it out. An import through the
// API never activates. A choice naming a folder
// that is on disk but failed its check is kept: fixing the folder brings
// the build back as active. The caller holds d.mu.
func (d *Dir) danglingLocked(engine, build string) bool {
	ref := Ref{Engine: engine, Build: build}
	if _, listed := d.pkgs[ref]; listed || d.root == "" || !ValidName(engine) || !ValidName(build) {
		return false
	}
	_, err := os.Lstat(d.pkgRoot(ref))
	return errors.Is(err, fs.ErrNotExist)
}

type activeDoc struct {
	Active map[string]string `json:"active"`
}

func (d *Dir) readActive() (map[string]string, error) {
	out := map[string]string{}
	if d.root == "" {
		return out, nil
	}
	b, err := os.ReadFile(filepath.Join(d.root, activeFile))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return out, nil
		}
		return out, err
	}
	var doc activeDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return out, fmt.Errorf("unreadable, no build is active until it is fixed: %v", err)
	}
	for k, v := range doc.Active {
		out[k] = v
	}
	return out, nil
}

func (d *Dir) writeActive(m map[string]string) error {
	if d.root == "" {
		return ErrNoRoot
	}
	b, err := json.MarshalIndent(activeDoc{Active: m}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d.root, storeDirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(d.root, ".active-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(d.root, activeFile)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// Open returns the file of a program package for a node platform, verified
// against its listed size and sha256 (a file already hashed and not changed
// since is not hashed again).
func (d *Dir) Open(ref Ref, platform, path string) (io.ReadCloser, File, error) {
	pkg, ok := d.Get(ref)
	if !ok {
		return nil, File{}, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	files, ok := pkg.Platforms[platform]
	if !ok {
		return nil, File{}, fmt.Errorf("%w: %s on %q", ErrNoPlatform, ref, platform)
	}
	f, ok := findFile(files, path)
	if !ok {
		return nil, File{}, fmt.Errorf("%w: %s", ErrNoFile, path)
	}
	fh, err := d.openVerified(diskPath(d.pkgRoot(ref), "program", platform, f.Path), f)
	if err != nil {
		return nil, File{}, err
	}
	return fh, f, nil
}

// ProgramPath returns the on-disk path of program file path of ref for
// platform, verified against its manifest entry as it is opened (Open), and
// the build's folder for that platform ({engine_dir}). The file is closed
// again: the caller execs it by path, so the check holds only while the
// build cannot change, which the store's use rules ensure for a build an
// instance names (docs/script-profiles.md, "No window between the check
// and the exec").
func (d *Dir) ProgramPath(ref Ref, platform, path string) (string, string, error) {
	fh, f, err := d.Open(ref, platform, path)
	if err != nil {
		return "", "", err
	}
	fh.Close()
	return diskPath(d.pkgRoot(ref), "program", platform, f.Path), filepath.Join(d.pkgRoot(ref), platform), nil
}

func (d *Dir) ToolPath(ref Ref, platform, name string) (string, error) {
	pkg, ok := d.Get(ref)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	files, ok := pkg.Tools[platform]
	if !ok {
		return "", fmt.Errorf("%w: %s has no tools for %q", ErrNoPlatform, ref, platform)
	}
	f, ok := findFile(files, name)
	if !ok {
		return "", fmt.Errorf("%w: tool %s", ErrNoFile, name)
	}
	dp := diskPath(d.pkgRoot(ref), "tool", platform, f.Path)
	fh, err := d.openVerified(dp, f)
	if err != nil {
		return "", err
	}
	fh.Close()
	return dp, nil
}

func (d *Dir) pkgRoot(ref Ref) string { return filepath.Join(d.root, ref.Engine, ref.Build) }

func findFile(files []File, path string) (File, bool) {
	for _, f := range files {
		if f.Path == path {
			return f, true
		}
	}
	return File{}, false
}

// openVerified opens dp and checks the open handle against f, so the bytes
// read afterwards are the bytes that were checked.
func (d *Dir) openVerified(dp string, f File) (*os.File, error) {
	if li, err := os.Lstat(dp); err != nil || !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is missing or not a regular file", ErrVerify, f.Path)
	}
	fh, err := os.Open(dp)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrVerify, f.Path, err)
	}
	st, err := fh.Stat()
	if err != nil {
		fh.Close()
		return nil, fmt.Errorf("%w: %s: %v", ErrVerify, f.Path, err)
	}
	if st.Size() != f.Size {
		fh.Close()
		return nil, fmt.Errorf("%w: %s is %d bytes, listed as %d", ErrVerify, f.Path, st.Size(), f.Size)
	}
	s, seen := d.stampOf(dp)
	if seen && s.size == st.Size() && s.mod.Equal(st.ModTime()) && s.sha == f.SHA256 {
		return fh, nil
	}
	got, _, err := hashReader(fh)
	if err == nil && got != f.SHA256 {
		err = fmt.Errorf("sha256 %s, listed as %s", got, f.SHA256)
	}
	if err != nil {
		fh.Close()
		return nil, fmt.Errorf("%w: %s: %v", ErrVerify, f.Path, err)
	}
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		fh.Close()
		return nil, err
	}
	d.setStamp(dp, verifiedStamp{st.Size(), st.ModTime(), f.SHA256})
	return fh, nil
}

func (d *Dir) stampOf(dp string) (verifiedStamp, bool) {
	d.vmu.Lock()
	defer d.vmu.Unlock()
	s, ok := d.verified[dp]
	return s, ok
}

func (d *Dir) setStamp(dp string, s verifiedStamp) {
	d.vmu.Lock()
	defer d.vmu.Unlock()
	d.verified[dp] = s
}

func clonePackage(p Package) Package {
	c := p
	c.Platforms = cloneFiles(p.Platforms)
	c.Tools = cloneFiles(p.Tools)
	c.Lib = make(map[string][]byte, len(p.Lib))
	for k, v := range p.Lib {
		c.Lib[k] = append([]byte(nil), v...)
	}
	return c
}

func cloneFiles(m map[string][]File) map[string][]File {
	c := make(map[string][]File, len(m))
	for k, v := range m {
		c[k] = append([]File(nil), v...)
	}
	return c
}
