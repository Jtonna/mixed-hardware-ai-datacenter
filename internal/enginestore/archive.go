package enginestore

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Importing a package from an archive while Potluck runs (docs/engine-packages.md
// "Import"). The archive is one tar (optionally gzip-compressed) of one
// package build: engine.json and the platform, tools and lib folders at its
// root, or inside one top folder. It is streamed into a staging folder inside
// the store, never held in memory; every entry is checked as it arrives
// (only regular files and folders, clean relative names, the limits); the
// staged tree then gets the same full verification as at open, every file
// hashed; and only then is it moved into place with one rename. A failed or
// cancelled import leaves nothing behind. Import never changes which build
// of an engine is active.

// Limits bound one archive import. A zero field takes its default.
type Limits struct {
	MaxBytes     int64 // the sum of the files' sizes (default 16 GiB)
	MaxFiles     int   // file entries (default 10,000)
	MaxFileBytes int64 // one file (default 8 GiB)
	// MinFreeBytes is what the store's disk keeps free: a file that would
	// leave less is refused as a full disk (default 1 GiB), so an import
	// never fills the disk the scheduler's database shares. Checked only
	// when ImportOptions.FreeBytes can tell.
	MinFreeBytes int64
}

// Default limits: a CUDA build of about 2 GB is well inside them.
const (
	DefaultMaxBytes     = 16 << 30
	DefaultMaxFiles     = 10000
	DefaultMaxFileBytes = 8 << 30
	DefaultMinFreeBytes = 1 << 30
)

// WithDefaults fills the zero fields.
func (l Limits) WithDefaults() Limits {
	if l.MaxBytes <= 0 {
		l.MaxBytes = DefaultMaxBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = DefaultMaxFiles
	}
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MinFreeBytes <= 0 {
		l.MinFreeBytes = DefaultMinFreeBytes
	}
	return l
}

// ArchiveCap is the most archive bytes an import with these limits reads:
// the files plus tar's headers and padding (at most 1.5 KiB per entry with a
// long name) and some slack. A gzip archive is smaller, never larger in practice.
func (l Limits) ArchiveCap() int64 {
	l = l.WithDefaults()
	return l.MaxBytes + int64(l.MaxFiles)*2048 + 1<<20
}

// ImportOptions are the choices of one archive import.
type ImportOptions struct {
	// Merge adds the archive's platforms (and tools platforms) to a build
	// that is already in the store; see mergeInto. Without it an existing
	// build is refused unless the archive is the same package.
	Merge  bool
	Limits Limits
	// FreeBytes reads the free space of the store's disk; ok false when it
	// cannot be told (the reserve is then not checked). Nil: not checked.
	FreeBytes func() (free uint64, ok bool)
}

// ImportResult is what an archive import did.
type ImportResult struct {
	Ref
	// Created: the build was new. Unchanged: the store already held exactly
	// this content (nothing was written). Added: the platforms (and
	// "tools/<platform>") a merge added to an existing build.
	Created   bool     `json:"created"`
	Unchanged bool     `json:"unchanged"`
	Added     []string `json:"added,omitempty"`
	// Platforms and Tools are the build's platforms after the import.
	Platforms []string `json:"platforms"`
	Tools     []string `json:"tools,omitempty"`
	Files     int      `json:"files"`         // file entries in the archive
	Bytes     int64    `json:"bytes"`         // their total size
	Archive   int64    `json:"archive_bytes"` // bytes of the archive as received
	SHA256    string   `json:"archive_sha256"`
	Manifest  string   `json:"manifest_sha256"` // of the build's engine.json now
	// LabelsCarried are the tags and note a merge carried over to the
	// merged build (labels.go putMerged); nil when it carried none.
	LabelsCarried *Labels `json:"labels_carried,omitempty"`
}

// Errors of an archive import, besides ErrInvalid, ErrVerify and ErrExists.
var (
	ErrUnsafeArchive = errors.New("unsafe archive entry")
	ErrTooLarge      = errors.New("the archive exceeds an import limit")
	ErrBusy          = errors.New("an import of that engine build is already under way")
	ErrStream        = errors.New("the archive's stream broke off")
	ErrImportRunning = errors.New("another engine import is under way; the store takes one at a time, try again when it ends")
	ErrMergeConflict = errors.New("the merge would change what the build already holds")
	ErrNoSpace       = errors.New("the store's disk is full")
	ErrActive        = errors.New("that build is the active build of its engine")
	ErrInUse         = errors.New("that build is in use")
	// ErrActiveNotSaved: a removal is done (the build is gone) but the
	// stored active choice could not be written; it still names the
	// removed build until the next write, and the store treats such a
	// choice as none (danglingLocked).
	ErrActiveNotSaved = errors.New("the build is removed, but the stored active choice could not be written")
	// ErrStoreChanged: the build's folder is not as the store last read it
	// (missing, or missing files it lists); a rescan settles it.
	ErrStoreChanged = errors.New("the build's folder is not as the store last read it; rescan the store (POST /api/engines/rescan) and try again")
)

// removeTree deletes a folder and all in it, and discardRename renames a
// build folder to trash (tests make them stop half way, or fail).
var (
	removeTree    = os.RemoveAll
	discardRename = os.Rename
)

// ImportArchive reads one package archive from r into the store. See the
// comment at the top of this file; merge rules are at mergeInto.
func (d *Dir) ImportArchive(ctx context.Context, r io.Reader, o ImportOptions) (res ImportResult, err error) {
	if d.root == "" {
		return res, ErrNoRoot
	}
	lim := o.Limits.WithDefaults()
	if !d.uploadMu.TryLock() {
		return res, ErrImportRunning
	}
	defer d.uploadMu.Unlock()
	if err := os.MkdirAll(d.root, storeDirMode); err != nil {
		return res, diskErr(err)
	}
	stage, err := d.newStage()
	if err != nil {
		return res, diskErr(err)
	}
	defer d.dropStage(stage)

	h := sha256.New()
	cr := &capReader{r: r, h: h, max: lim.ArchiveCap()}
	files, bytes, err := extract(ctx, cr, stage, lim, o.FreeBytes)
	if err == nil {
		// the rest of the stream (tar's end blocks, gzip's trailer) counts
		// toward the archive's sha256 and size too
		_, err = io.Copy(io.Discard, cr)
	}
	if err != nil {
		if cr.err != nil && !errors.Is(err, ErrTooLarge) {
			err = fmt.Errorf("%w: %w", ErrStream, cr.err)
		}
		return res, diskErr(err)
	}
	res.Files, res.Bytes, res.Archive, res.SHA256 = files, bytes, cr.n, hex.EncodeToString(h.Sum(nil))

	pkgDir, err := packageRoot(stage)
	if err != nil {
		return res, err
	}
	pkg, manifestSHA, stamps, err := loadPackageStampedCtx(ctx, pkgDir, nil) // every file hashed
	if err != nil {
		return res, err
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	res.Ref = pkg.Ref
	if !d.claim(pkg.Ref) {
		return res, fmt.Errorf("%w: %s", ErrBusy, pkg.Ref)
	}
	defer d.unclaim(pkg.Ref)

	d.importMu.Lock()
	defer d.importMu.Unlock()
	final := d.pkgRoot(pkg.Ref)
	_, lerr := os.Lstat(final)
	if _, listed := d.Get(pkg.Ref); listed && lerr != nil {
		// a merge's swap left it aside (or the folder went): a new folder
		// now would lose the build's platforms; a rescan puts it back
		return res, fmt.Errorf("%w: %s is listed but its folder is missing", ErrStoreChanged, pkg.Ref)
	}
	if lerr == nil {
		have, ok := d.Get(pkg.Ref)
		if !ok {
			return res, fmt.Errorf("%w: %s is in the store's folder but failed its check (see problems); remove it first", ErrExists, pkg.Ref)
		}
		haveSHA, err := manifestSHAOf(final)
		if err != nil {
			return res, err
		}
		if haveSHA == manifestSHA {
			res.Unchanged, res.Manifest = true, haveSHA
			fillLists(&res, have)
			return res, nil
		}
		if !o.Merge {
			return res, fmt.Errorf("%w: %s holds other content; import it under a new build name, or add platforms with merge", ErrExists, pkg.Ref)
		}
		return d.mergeInto(ctx, res, have, final, pkgDir, o.FreeBytes, lim.MinFreeBytes)
	}
	if err := applyModes(pkgDir, pkg); err != nil {
		return res, diskErr(err)
	}
	if err := os.MkdirAll(filepath.Dir(final), storeDirMode); err != nil {
		return res, diskErr(err)
	}
	if err := os.Rename(pkgDir, final); err != nil {
		return res, diskErr(err)
	}
	_ = d.writeStamp(pkg.Ref, manifestSHA, stamps) // best effort (stamp.go)
	d.seedStamps(pkg.Ref, stamps)
	d.dropLabels(pkg.Ref) // a new build starts with none (labels.go)
	d.put(pkg)
	res.Created, res.Manifest = true, manifestSHA
	fillLists(&res, pkg)
	return res, nil
}

func fillLists(res *ImportResult, p Package) {
	res.Platforms = sortedNames(p.Platforms)
	res.Tools = sortedNames(p.Tools)
	if res.Platforms == nil {
		res.Platforms = []string{}
	}
}

func sortedNames(m map[string][]File) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func manifestSHAOf(pkgDir string) (string, error) {
	b, err := readLimited(filepath.Join(pkgDir, ManifestName), maxManifestBytes)
	if err != nil {
		return "", err
	}
	return shaHex(b), nil
}

// put makes a package visible to readers without touching the active build.
func (d *Dir) put(pkg Package) { d.putDigests(pkg, DigestsOf(pkg)) }

// putDigests is put with pkg's digests already computed.
func (d *Dir) putDigests(pkg Package, dg Digests) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pkgs[pkg.Ref], d.digests[pkg.Ref] = pkg, dg
	d.dropProblemsLocked(pkg.Ref)
}

func (d *Dir) dropProblemsLocked(ref Ref) {
	kept := d.problems[:0:0]
	for _, p := range d.problems {
		if p.Engine == ref.Engine && p.Build == ref.Build {
			continue
		}
		kept = append(kept, p)
	}
	d.problems = kept
}

// ---- staging folders and claims ----

// newStage makes a staging folder in the store's root. It is named and
// marked live before it exists, so a rescan meanwhile never sweeps it.
func (d *Dir) newStage() (string, error) {
	for range 8 {
		name, err := stageName("")
		if err != nil {
			return "", err
		}
		d.markStage(name, true)
		dir := filepath.Join(d.root, name)
		err = os.Mkdir(dir, 0o700)
		if err == nil {
			return dir, nil
		}
		d.markStage(name, false)
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("no free staging folder name")
}

// stageName is a new staging folder name: .staging-<kind><16 hex digits>.
func stageName(kind string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return stagingPrefix + kind + hex.EncodeToString(b[:]), nil
}

func (d *Dir) dropStage(dir string) {
	removeTree(dir)
	d.markStage(filepath.Base(dir), false)
}

func (d *Dir) markStage(name string, live bool) {
	d.smu.Lock()
	defer d.smu.Unlock()
	if live {
		d.stages[name] = true
	} else {
		delete(d.stages, name)
	}
}

func (d *Dir) liveStage(name string) bool {
	d.smu.Lock()
	defer d.smu.Unlock()
	return d.stages[name]
}

// claim marks ref as being imported; false if another import has it.
func (d *Dir) claim(ref Ref) bool {
	d.smu.Lock()
	defer d.smu.Unlock()
	if d.claims[ref] {
		return false
	}
	d.claims[ref] = true
	return true
}

func (d *Dir) unclaim(ref Ref) {
	d.smu.Lock()
	defer d.smu.Unlock()
	delete(d.claims, ref)
}

// ---- reading the archive ----

// capReader counts and hashes what is read and refuses more than max bytes.
type capReader struct {
	r   io.Reader
	h   hash.Hash
	n   int64
	max int64
	// err is the stream's own read error (not EOF): a client gone, a
	// timeout. It wins over what the tar or gzip reader makes of it.
	err error
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.n >= c.max {
		// one byte more tells a stream that ends here from one that does not
		var one [1]byte
		k, err := c.r.Read(one[:])
		if k > 0 {
			return 0, fmt.Errorf("%w: the archive is larger than %d bytes", ErrTooLarge, c.max)
		}
		if err == nil {
			err = io.ErrNoProgress
		}
		return 0, err
	}
	if rem := c.max - c.n; int64(len(p)) > rem {
		p = p[:rem]
	}
	k, err := c.r.Read(p)
	c.n += int64(k)
	c.h.Write(p[:k])
	if err != nil && err != io.EOF && c.err == nil {
		c.err = err
	}
	return k, err
}

// ctxReader stops a copy when ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// maxSkippedEntries bounds the entries extract reads and skips (the root
// folder, pax global headers): a real archive has one or two.
const maxSkippedEntries = 16

// discardHash is a hash.Hash that keeps nothing (capReader on the gzip
// stream counts only).
type discardHash struct{}

func (discardHash) Write(p []byte) (int, error) { return len(p), nil }
func (discardHash) Sum(b []byte) []byte         { return b }
func (discardHash) Reset()                      {}
func (discardHash) Size() int                   { return 0 }
func (discardHash) BlockSize() int              { return 1 }

// extract writes the archive's files under stage. gzip is recognised by its
// magic bytes; anything else is read as tar.
func extract(ctx context.Context, r io.Reader, stage string, lim Limits, freeBytes func() (uint64, bool)) (files int, total int64, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var src io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return 0, 0, invalid("gzip: %v", err)
		}
		zr.Multistream(false)
		defer zr.Close()
		// what the gzip stream expands to is capped like the archive itself:
		// headers and padding of the allowed files fit in ArchiveCap
		src = &capReader{r: zr, h: discardHash{}, max: lim.ArchiveCap()}
	}
	tr := tar.NewReader(src)
	seen := map[string]bool{}
	dirs, skipped := 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return files, total, err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, ErrTooLarge) {
				return files, total, err
			}
			return files, total, invalid("not a readable tar archive: %v", err)
		}
		// every header counts: the root folder and pax global headers are
		// skipped, but only a few of them (an archive of nothing else would
		// otherwise keep the import busy reading headers)
		skip := hdr.Typeflag == tar.TypeXGlobalHeader // git archive's pax_global_header: metadata only
		name := ""
		if !skip {
			if name, err = entryName(hdr.Name); err != nil {
				return files, total, err
			}
			skip = name == "" // the archive's own root folder
		}
		if skip {
			if skipped++; skipped > maxSkippedEntries {
				return files, total, fmt.Errorf("%w: more than %d root folder or global header entries", ErrTooLarge, maxSkippedEntries)
			}
			continue
		}
		target := filepath.Join(stage, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			// folders count too: an archive of nothing but folder entries
			// would otherwise make millions of them within the byte cap
			if dirs++; dirs > lim.MaxFiles {
				return files, total, fmt.Errorf("%w: more than %d folders", ErrTooLarge, lim.MaxFiles)
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return files, total, entryErr(name, err)
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
		case tar.TypeSymlink, tar.TypeLink:
			return files, total, fmt.Errorf("%w: %s is a link (to %q); engine packages hold regular files only: replace it by a copy of its target (llm-scheduler engine pack --follow-links does)",
				ErrUnsafeArchive, name, hdr.Linkname)
		default:
			return files, total, fmt.Errorf("%w: %s is not a regular file or folder (tar type %q)", ErrUnsafeArchive, name, hdr.Typeflag)
		}
		if seen[name] {
			return files, total, fmt.Errorf("%w: %s appears twice", ErrUnsafeArchive, name)
		}
		seen[name] = true
		files++
		if files > lim.MaxFiles {
			return files, total, fmt.Errorf("%w: more than %d files", ErrTooLarge, lim.MaxFiles)
		}
		if hdr.Size < 0 || hdr.Size > lim.MaxFileBytes {
			return files, total, fmt.Errorf("%w: %s is %d bytes, more than the %d a file may have", ErrTooLarge, name, hdr.Size, lim.MaxFileBytes)
		}
		total += hdr.Size
		if total > lim.MaxBytes {
			return files, total, fmt.Errorf("%w: the files add up to more than %d bytes", ErrTooLarge, lim.MaxBytes)
		}
		if freeBytes != nil {
			if free, ok := freeBytes(); ok && int64(free) < hdr.Size+lim.MinFreeBytes {
				return files, total, fmt.Errorf("%w: %s needs %d bytes and the disk has %d free; an import keeps %d free (LLM_SCHEDULER_ENGINE_IMPORT_MIN_FREE_BYTES)",
					ErrNoSpace, name, hdr.Size, free, lim.MinFreeBytes)
			}
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return files, total, entryErr(name, err)
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return files, total, entryErr(name, err)
		}
		n, err := io.Copy(f, ctxReader{ctx, tr})
		cerr := f.Close()
		if err == nil {
			err = cerr
		}
		if err == nil && n != hdr.Size {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return files, total, entryErr(name, err)
		}
	}
	return files, total, nil
}

// entryName is a tar entry's name as a clean package path; "" for the
// archive's root ("." or "./"). Absolute names, "..", backslashes, colons
// and control characters are refused, never rewritten.
func entryName(raw string) (string, error) {
	n := raw
	for strings.HasPrefix(n, "./") {
		n = n[2:]
	}
	n = strings.TrimSuffix(n, "/")
	if n == "" || n == "." {
		return "", nil
	}
	if err := checkPath(n); err != nil {
		return "", fmt.Errorf("%w: %q: %v", ErrUnsafeArchive, raw, err)
	}
	return n, nil
}

func entryErr(name string, err error) error {
	if errors.Is(err, ErrTooLarge) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isNoSpace(err) {
		return fmt.Errorf("%w: writing %s: %v", ErrNoSpace, name, err)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return invalid("%s: the archive ends inside the file", name)
	}
	var pe *os.PathError
	if errors.As(err, &pe) && (errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EEXIST)) {
		return fmt.Errorf("%w: %s clashes with another entry of the archive", ErrUnsafeArchive, name)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// diskErr tells a full disk apart from other errors.
func diskErr(err error) error {
	if err != nil && isNoSpace(err) && !errors.Is(err, ErrNoSpace) {
		return fmt.Errorf("%w: %v", ErrNoSpace, err)
	}
	return err
}

func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrNoSpace) || errors.Is(err, errDiskFullWindows)
}

// packageRoot is where engine.json is: the staging folder itself, or the one
// folder it holds (an archive made of a folder, "tar -czf x.tgz mybuild/").
func packageRoot(stage string) (string, error) {
	if _, err := os.Lstat(filepath.Join(stage, ManifestName)); err == nil {
		return stage, nil
	}
	ents, err := os.ReadDir(stage)
	if err != nil {
		return "", err
	}
	if len(ents) == 1 && ents[0].IsDir() {
		inner := filepath.Join(stage, ents[0].Name())
		if _, err := os.Lstat(filepath.Join(inner, ManifestName)); err == nil {
			return inner, nil
		}
	}
	return "", invalid("the archive has no engine.json at its root (or inside its one top folder)")
}
