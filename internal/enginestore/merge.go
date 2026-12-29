package enginestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// Adding platforms to a build (ImportOptions.Merge).
//
// A script names an engine build once and every node it places a role on
// takes that build's folder for the node's own platform (can_run checks
// that the build lists it). So the Vulkan and the CUDA programs of one
// upstream release belong under one build, and they are rarely built at the
// same moment. A merge archive is a complete, valid package on its own (its
// engine.json lists exactly the files it carries) with the same engine,
// build and runtime program. It may:
//
//   - add platforms and tools platforms the build does not have;
//   - repeat ones it has only with exactly the same file list (path, size,
//     sha256, mode), which are then left as they are;
//   - carry a lib only if it is exactly the build's lib.
//
// Anything that would change a file the build already holds is refused
// (ErrMergeConflict), so instances and agents that took the build keep
// getting the same bytes. The merged build is made beside the old one: the
// old files are hard-linked (copied where links are not possible) into a
// new staging folder, the new platform folders moved in, a merged
// engine.json written, and the whole build verified again with every file
// hashed. Then the new folder takes the old one's place in one step
// (renameat2 RENAME_EXCHANGE on Linux; two renames elsewhere) and the old
// one is removed. The old files are never written, and their modes are
// never changed: they are the live build's inodes (hard links); only the
// added files and copies get the modes engine.json lists.

func (d *Dir) mergeInto(ctx context.Context, res ImportResult, have Package, final, pkgDir string, freeBytes func() (uint64, bool), minFree int64) (ImportResult, error) {
	// the build's folder is in place, so an earlier aside of it is a stale
	// copy: discarded first, so that this merge's swap never leaves a
	// second aside of one build (the table at settleStaging)
	if err := d.removeAsidesOf(have.Ref); err != nil {
		return res, err
	}
	oldBytes, err := readLimited(filepath.Join(final, ManifestName), maxManifestBytes)
	if err != nil {
		return res, err
	}
	om, err := parseManifest(oldBytes)
	if err != nil {
		return res, fmt.Errorf("%w: the stored engine.json of %s: %v", ErrMergeConflict, have.Ref, err)
	}
	newBytes, err := readLimited(filepath.Join(pkgDir, ManifestName), maxManifestBytes)
	if err != nil {
		return res, err
	}
	nm, err := parseManifest(newBytes)
	if err != nil {
		return res, err
	}
	if om.Runtime != RuntimeProgram || nm.Runtime != RuntimeProgram {
		return res, fmt.Errorf("%w: only runtime program builds take platforms (stored %s, archive %s)", ErrMergeConflict, om.Runtime, nm.Runtime)
	}
	if len(nm.Lib) > 0 && !sameLib(om.Lib, nm.Lib) {
		return res, fmt.Errorf("%w: the archive's lib differs from the build's; a merge adds platforms only", ErrMergeConflict)
	}
	if err := complete(final, om, have); err != nil {
		return res, fmt.Errorf("%w: %s: %v", ErrStoreChanged, have.Ref, err)
	}
	var addPlat, addTools []string
	for _, group := range []struct {
		kind     string
		old, new map[string]manifestPlatform
		add      *[]string
	}{{"platform", om.Platforms, nm.Platforms, &addPlat}, {"tools platform", om.Tools, nm.Tools, &addTools}} {
		for _, name := range sortedKeys(group.new) {
			if o, ok := group.old[name]; ok {
				if !sameFiles(o.Files, group.new[name].Files) {
					return res, fmt.Errorf("%w: %s %s is already in %s with other files; a merge only adds what is not there (import a new build instead)",
						ErrMergeConflict, group.kind, name, have.Ref)
				}
				continue
			}
			*group.add = append(*group.add, name)
		}
	}
	if len(addPlat) == 0 && len(addTools) == 0 {
		res.Unchanged, res.Manifest = true, shaHex(oldBytes)
		fillLists(&res, have)
		return res, nil
	}
	merged := *om
	merged.Platforms = maps2(om.Platforms)
	merged.Tools = maps2(om.Tools)
	for _, p := range addPlat {
		merged.Platforms[p] = nm.Platforms[p]
	}
	for _, p := range addTools {
		merged.Tools[p] = nm.Tools[p]
	}
	mb, err := encodeManifest(&merged)
	if err != nil {
		return res, err
	}

	stage, err := d.newStage()
	if err != nil {
		return res, diskErr(err)
	}
	defer d.dropStage(stage)
	// the build's own files, linked (or copied, after a free-space check,
	// where a link is not possible) as they are
	copied := map[string]bool{}
	for _, rel := range listedPaths(om) {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		didCopy, err := linkOrCopy(filepath.Join(final, filepath.FromSlash(rel)), filepath.Join(stage, filepath.FromSlash(rel)), freeBytes, minFree)
		if err != nil {
			return res, diskErr(err)
		}
		if didCopy {
			copied[rel] = true
		}
	}
	for _, p := range addPlat {
		if err := os.Rename(filepath.Join(pkgDir, p), filepath.Join(stage, p)); err != nil {
			return res, diskErr(err)
		}
	}
	for _, p := range addTools {
		if err := os.MkdirAll(filepath.Join(stage, "tools"), 0o755); err != nil {
			return res, diskErr(err)
		}
		if err := os.Rename(filepath.Join(pkgDir, "tools", p), filepath.Join(stage, "tools", p)); err != nil {
			return res, diskErr(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stage, ManifestName), mb, 0o644); err != nil {
		return res, diskErr(err)
	}
	pkg, manifestSHA, stamps, err := loadPackageStampedCtx(ctx, stage, nil) // the whole build, every file hashed
	if err != nil {
		return res, fmt.Errorf("the merged build does not verify: %w", err)
	}
	if pkg.Ref != have.Ref {
		return res, fmt.Errorf("%w: the merged build names %s", ErrMergeConflict, pkg.Ref)
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	// modes: never on a hard link into the live build
	added := map[string]bool{}
	for _, p := range addPlat {
		added[p] = true
	}
	for _, t := range addTools {
		added["tools/"+t] = true
	}
	if err := applyModesWhere(stage, pkg, func(top, rel string) bool { return added[top] || copied[rel] }); err != nil {
		return res, diskErr(err)
	}
	if err := d.replaceFolder(stage, final); err != nil {
		return res, diskErr(err)
	}
	_ = d.writeStamp(pkg.Ref, manifestSHA, stamps)
	d.seedStamps(pkg.Ref, stamps)
	res.LabelsCarried = d.putMerged(have, pkg)
	res.Manifest = manifestSHA
	res.Added = append(res.Added, addPlat...)
	for _, t := range addTools {
		res.Added = append(res.Added, "tools/"+t)
	}
	fillLists(&res, pkg)
	return res, nil
}

// replaceFolder puts the folder at stage in final's place. With an atomic
// exchange, stage then holds the old folder (its caller removes it);
// otherwise the old folder is renamed aside first and put back if the
// second rename fails.
func (d *Dir) replaceFolder(stage, final string) error {
	ok, err := swapExchange(stage, final)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	aside, err := d.asideName()
	if err != nil {
		return err
	}
	if err := swapRename(final, aside); err != nil {
		d.markStage(filepath.Base(aside), false)
		return err
	}
	// From here until the second rename, the old build is only at aside: a
	// crash leaves it there, and the next scan puts it back (restoreAside).
	if err := swapRename(stage, final); err != nil {
		if rerr := swapRename(aside, final); rerr != nil {
			// kept: no longer live, so the next rescan puts it back
			d.markStage(filepath.Base(aside), false)
			return errors.Join(err, fmt.Errorf("the old build is kept at %s and is put back by the next rescan or start: %w", aside, rerr))
		}
		d.markStage(filepath.Base(aside), false)
		return err
	}
	if !d.discardBuild(aside) {
		d.markStage(filepath.Base(aside), false) // whole; the next scan discards it
	}
	return nil
}

// swapExchange and swapRename are the swap's steps (tests replace them to
// take the fallback and to fail it).
var (
	swapExchange = exchange
	swapRename   = os.Rename
	linkFile     = os.Link // linkOrCopy's link (tests make it fail)
)

// asideName is a new, live, not yet existing staging path for a build moved
// aside by a merge's swap. A scan puts such a folder back when its build's
// folder is missing (restoreAside), and discards it otherwise (the table
// at settleStaging).
func (d *Dir) asideName() (string, error) { return d.liveStageName(asidePrefix) }

// trashName is a new, live staging path for a build being removed; a scan
// removes it.
func (d *Dir) trashName() (string, error) { return d.liveStageName("removed-") }

const asidePrefix = "aside-"

func (d *Dir) liveStageName(kind string) (string, error) {
	name, err := stageName(kind)
	if err != nil {
		return "", err
	}
	d.markStage(name, true)
	return filepath.Join(d.root, name), nil
}

// linkOrCopy hard-links src to dst, or copies it where a link is not
// possible, after checking that the copy leaves minFree on the disk. It
// reports whether it copied.
func linkOrCopy(src, dst string, freeBytes func() (uint64, bool), minFree int64) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	if err := linkFile(src, dst); err == nil {
		return false, nil
	}
	if freeBytes != nil {
		fi, err := os.Stat(src)
		if err != nil {
			return false, err
		}
		if free, ok := freeBytes(); ok && int64(free) < fi.Size()+minFree {
			return false, fmt.Errorf("%w: copying %s needs %d bytes and the disk has %d free; an import keeps %d free (LLM_SCHEDULER_ENGINE_IMPORT_MIN_FREE_BYTES)",
				ErrNoSpace, filepath.Base(src), fi.Size(), free, minFree)
		}
	}
	return true, copyFile(src, dst)
}

// complete checks that the build's folder is one a merge can build on: its
// engine.json lists every platform and tools platform the store lists for
// the build, and every file it lists is there, a regular file of the
// listed size. (The merged build is hashed in full afterwards; this stops
// a merge on a folder changed or emptied since the last scan before
// anything is built.)
func complete(final string, m *manifest, have Package) error {
	for name := range have.Platforms {
		if _, ok := m.Platforms[name]; !ok {
			return fmt.Errorf("its engine.json no longer lists platform %s", name)
		}
	}
	for name := range have.Tools {
		if _, ok := m.Tools[name]; !ok {
			return fmt.Errorf("its engine.json no longer lists tools platform %s", name)
		}
	}
	check := func(rel string, size int64) error {
		fi, err := os.Lstat(filepath.Join(final, filepath.FromSlash(rel)))
		switch {
		case err != nil:
			return fmt.Errorf("%s is missing", rel)
		case !fi.Mode().IsRegular():
			return fmt.Errorf("%s is not a regular file", rel)
		case size >= 0 && fi.Size() != size:
			return fmt.Errorf("%s has %d bytes, engine.json lists %d", rel, fi.Size(), size)
		}
		return nil
	}
	for _, group := range []struct {
		prefix string
		plats  map[string]manifestPlatform
	}{{"", m.Platforms}, {"tools/", m.Tools}} {
		for name, p := range group.plats {
			for _, f := range p.Files {
				if err := check(group.prefix+name+"/"+f.Path, f.Size); err != nil {
					return err
				}
			}
		}
	}
	for _, l := range m.Lib {
		if err := check(l.Path, -1); err != nil {
			return err
		}
	}
	return nil
}

// listedPaths are the package-relative paths of every file a manifest lists.
func listedPaths(m *manifest) []string {
	var out []string
	for name, p := range m.Platforms {
		for _, f := range p.Files {
			out = append(out, name+"/"+f.Path)
		}
	}
	for name, p := range m.Tools {
		for _, f := range p.Files {
			out = append(out, "tools/"+name+"/"+f.Path)
		}
	}
	for _, l := range m.Lib {
		out = append(out, l.Path)
	}
	sort.Strings(out)
	return out
}

func sameFiles(a, b []File) bool {
	key := func(fs []File) []string {
		out := make([]string, len(fs))
		for i, f := range fs {
			out[i] = fmt.Sprintf("%s\x00%s\x00%d\x00%s", f.Path, f.SHA256, f.Size, f.Mode)
		}
		sort.Strings(out)
		return out
	}
	return slices.Equal(key(a), key(b))
}

func sameLib(a, b []manifestLib) bool {
	key := func(ls []manifestLib) []string {
		out := make([]string, len(ls))
		for i, l := range ls {
			out[i] = l.Path + "\x00" + l.SHA256
		}
		sort.Strings(out)
		return out
	}
	return slices.Equal(key(a), key(b))
}

func maps2(m map[string]manifestPlatform) map[string]manifestPlatform {
	out := make(map[string]manifestPlatform, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// manifestOut is engine.json as Potluck writes it: no empty fields.
type manifestOut struct {
	Schema    int                         `json:"schema"`
	Engine    string                      `json:"engine"`
	Build     string                      `json:"build"`
	Runtime   string                      `json:"runtime"`
	Image     *manifestImage              `json:"image,omitempty"`
	Platforms map[string]manifestPlatform `json:"platforms,omitempty"`
	Tools     map[string]manifestPlatform `json:"tools,omitempty"`
	Lib       []manifestLib               `json:"lib,omitempty"`
}

// encodeManifest writes m as engine.json (files sorted by path), checked
// with the same parser the store uses.
func encodeManifest(m *manifest) ([]byte, error) {
	sortPlat := func(in map[string]manifestPlatform) map[string]manifestPlatform {
		if len(in) == 0 {
			return nil
		}
		out := make(map[string]manifestPlatform, len(in))
		for k, v := range in {
			fs := append([]File(nil), v.Files...)
			sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })
			out[k] = manifestPlatform{Files: fs}
		}
		return out
	}
	lib := append([]manifestLib(nil), m.Lib...)
	sort.Slice(lib, func(i, j int) bool { return lib[i].Path < lib[j].Path })
	out := manifestOut{Schema: m.Schema, Engine: m.Engine, Build: m.Build, Runtime: m.Runtime, Image: m.Image,
		Platforms: sortPlat(m.Platforms), Tools: sortPlat(m.Tools), Lib: lib}
	if len(out.Lib) == 0 {
		out.Lib = nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	if _, err := parseManifest(buf.Bytes()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- removal ----

// Remove takes a build out of the store. It is refused while the build is
// the active build of its engine (ErrActive; its uses are returned too, so
// one answer gives every reason) and while inUse names any use of it
// (ErrInUse; the uses are returned). inUse is asked twice: before
// anything changes, and again once the build is no longer listed (so no new
// plan can pick it), which closes the gap between the check and the
// removal; if the second answer names a use the build is listed again. The
// folder is then renamed out of place in one step and deleted. A build that
// is on disk but failed its check can be removed too; if the stored active
// choice names it, that dangling choice is dropped (the engine had no
// usable active build anyway). removedActive reports that.
func (d *Dir) Remove(ref Ref, inUse func(Ref) []string) (uses []string, removedActive bool, err error) {
	var f func(Ref, bool) []string
	if inUse != nil {
		f = func(r Ref, _ bool) []string { return inUse(r) }
	}
	uses, removedActive, _, err = d.remove(ref, f, false)
	return uses, removedActive, err
}

// RemoveBuild is Remove, except that an engine's last build may go even
// when it is the engine's active build: the engine then leaves the store
// with it, and the stored active choice for it is dropped (removedActive).
// inUse is told whether ref is its engine's last build (no other build of
// the engine is listed), so that the caller can ask about uses of the
// engine and not only of the build: a profile script that names the engine
// without a pin resolves its active build. Whether ref is the last build
// cannot change while RemoveBuild runs: imports and removals take the same
// lock. With another build listed, the active build is refused as by
// Remove.
func (d *Dir) RemoveBuild(ref Ref, inUse func(ref Ref, last bool) []string) (uses []string, removedActive bool, err error) {
	res, err := d.RemoveBuildResult(ref, inUse)
	return res.Uses, res.DroppedActive, err
}

// RemoveResult is what a removal did: the uses that refused it, whether
// it dropped the engine's active choice, and whether the engine left the
// store (EngineRemoved: the build was the engine's last listed build and
// no folder of the engine is left; read under the store's import lock, so
// an import of the engine or a broken folder's removal running at the
// same time cannot change the answer).
type RemoveResult struct {
	Uses          []string
	DroppedActive bool
	EngineRemoved bool
}

// RemoveBuildResult is RemoveBuild with the whole result.
func (d *Dir) RemoveBuildResult(ref Ref, inUse func(ref Ref, last bool) []string) (RemoveResult, error) {
	var res RemoveResult
	var err error
	res.Uses, res.DroppedActive, res.EngineRemoved, err = d.remove(ref, inUse, true)
	return res, err
}

func (d *Dir) remove(ref Ref, inUse func(Ref, bool) []string, allowLast bool) (uses []string, removedActive, engineGone bool, err error) {
	if d.root == "" {
		return nil, false, false, ErrNoRoot
	}
	if !ValidName(ref.Engine) || !ValidName(ref.Build) {
		return nil, false, false, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	d.importMu.Lock()
	defer d.importMu.Unlock()
	final := d.pkgRoot(ref)
	if fi, err := os.Lstat(final); err != nil || !fi.IsDir() {
		if _, listed := d.Get(ref); listed {
			return nil, false, false, fmt.Errorf("%w: %s is listed but its folder is missing", ErrStoreChanged, ref)
		}
		return nil, false, false, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	pkg, loaded, named := d.loadedAndNamed(ref)
	// a folder that failed its check is not listed and changes nothing an
	// engine resolves: removing it is never removing the engine's last build
	last := loaded && d.lastBuild(ref)
	lastOK := allowLast && last // the active build may go: no other build to make active
	if loaded && named && !lastOK {
		// every reason in one answer: the uses too (nothing changes)
		if inUse != nil {
			uses = inUse(ref, last)
		}
		return uses, false, false, fmt.Errorf("%w: %s; make another build active first", ErrActive, ref)
	}
	if inUse != nil {
		if uses = inUse(ref, last); len(uses) > 0 {
			return uses, false, false, fmt.Errorf("%w: %s: %s", ErrInUse, ref, strings.Join(uses, "; "))
		}
	}
	if loaded {
		// under d.mu: an activation since the check above refuses the
		// removal; once unlisted, the build cannot be activated
		if err := d.unlistUnlessActive(ref, lastOK); err != nil {
			return nil, false, false, err
		}
		if inUse != nil {
			if uses = inUse(ref, last); len(uses) > 0 {
				d.put(pkg)
				return uses, false, false, fmt.Errorf("%w: %s: %s", ErrInUse, ref, strings.Join(uses, "; "))
			}
		}
	}
	// an earlier copy a merge left aside must not come back as this build
	// once it is gone (the table at settleStaging)
	if err := d.removeAsidesOf(ref); err != nil {
		if loaded {
			d.put(pkg)
		}
		return nil, false, false, err
	}
	aside, err := d.trashName()
	if err != nil {
		if loaded {
			d.put(pkg)
		}
		return nil, false, false, err
	}
	defer d.dropStage(aside)
	if err := os.Rename(final, aside); err != nil {
		if loaded {
			d.put(pkg)
		}
		return nil, false, false, err
	}
	d.removeStamp(ref)
	d.forgetStamps(final)
	d.dropLabels(ref)
	removedActive, werr := d.forgetRemoved(ref)
	os.Remove(filepath.Dir(final)) // the engine's folder, when it is now empty
	os.Remove(filepath.Dir(d.stampPath(ref)))
	// still under importMu: no import of the engine can land meanwhile
	engineGone = last && !d.engineFoldersLeft(ref.Engine)
	if werr != nil {
		return nil, removedActive, engineGone, fmt.Errorf("%w: %s: %v", ErrActiveNotSaved, ref, werr)
	}
	return nil, removedActive, engineGone, nil
}

// engineFoldersLeft reports whether engine's folder in the store holds a
// folder (a build, listed or not); a stray file there is not a build.
func (d *Dir) engineFoldersLeft(engine string) bool {
	es, err := os.ReadDir(filepath.Join(d.root, engine))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist) // unreadable: say it may be there
	}
	for _, e := range es {
		if e.IsDir() {
			return true
		}
	}
	return false
}

func (d *Dir) loadedAndNamed(ref Ref) (Package, bool, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	pkg, loaded := d.pkgs[ref]
	return pkg, loaded, d.active[ref.Engine] == ref.Build
}

// lastBuild reports whether no other build of ref's engine is listed. The
// caller holds importMu, under which every change to the list is made
// (imports, rescans, removals), so the answer holds until it lets go.
func (d *Dir) lastBuild(ref Ref) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for r := range d.pkgs {
		if r.Engine == ref.Engine && r != ref {
			return false
		}
	}
	return true
}

// unlistUnlessActive takes ref off the list unless it is now its engine's
// active build (ErrActive): read and unlisted under one hold of d.mu, so an
// activation either lands before (and refuses the removal) or finds the
// build gone (ErrNotFound). lastOK lets the active build go: it is its
// engine's last build, which cannot change while the caller holds importMu
// (lastBuild).
func (d *Dir) unlistUnlessActive(ref Ref, lastOK bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active[ref.Engine] == ref.Build && !lastOK {
		return fmt.Errorf("%w: %s (it was made active meanwhile); make another build active first", ErrActive, ref)
	}
	delete(d.pkgs, ref)
	delete(d.digests, ref)
	return nil
}

// forgetRemoved drops a removed build's problems and the active choice if
// it names ref now (read under d.mu: a choice made meanwhile for another
// build is kept); it reports whether it dropped the choice. The build is
// gone either way, so the choice is dropped in memory even when
// .active.json cannot be written (err): the file then still names the
// removed build, which danglingLocked treats as no choice, after a restart
// too, and the next write leaves out.
func (d *Dir) forgetRemoved(ref Ref) (dropped bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dropProblemsLocked(ref)
	if d.active[ref.Engine] != ref.Build {
		return false, nil
	}
	next := map[string]string{}
	for k, v := range d.active {
		if k != ref.Engine && !d.danglingLocked(k, v) {
			next[k] = v
		}
	}
	err = d.writeActive(next)
	d.active = next
	return true, err
}

// forgetStamps drops openVerified's memory of the files under dir.
func (d *Dir) forgetStamps(dir string) {
	prefix := dir + string(filepath.Separator)
	d.vmu.Lock()
	defer d.vmu.Unlock()
	for p := range d.verified {
		if strings.HasPrefix(p, prefix) {
			delete(d.verified, p)
		}
	}
}

// EngineOnDisk reports whether any folder of engine is in the store, listed
// or not (a build that failed its check).
func (d *Dir) EngineOnDisk(engine string) bool {
	if d.root == "" || !ValidName(engine) {
		return false
	}
	fi, err := os.Lstat(filepath.Join(d.root, engine))
	return err == nil && fi.IsDir()
}

// OnDisk reports whether a folder for ref is in the store (loaded or not).
func (d *Dir) OnDisk(ref Ref) bool {
	if d.root == "" || !ValidName(ref.Engine) || !ValidName(ref.Build) {
		return false
	}
	fi, err := os.Lstat(d.pkgRoot(ref))
	return err == nil && fi.Mode()&fs.ModeType == fs.ModeDir
}
