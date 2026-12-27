package enginestore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Making packages on an operator's machine (llm-scheduler engine manifest
// and engine pack): GenerateManifest writes the engine.json of a package
// folder from the files it holds, and Pack writes the archive that
// Dir.ImportArchive (POST /api/engines/import) takes. Both apply the store's
// own rules (parseManifest, the folder layout), so a folder they accept is
// one the store accepts.

// ManifestOptions say what GenerateManifest cannot read from the files.
// Empty fields are taken from the folder's engine.json when it has one.
type ManifestOptions struct {
	Engine, Build string
	Runtime       string // "program" (default) or "container"
	Image         string // runtime container: name@sha256:<64 hex>
	// Exec are path.Match patterns (against a file's path in its platform
	// folder, and against its base name) of files listed with mode 0755,
	// for folders made on a system without the executable bit. A file
	// that has an executable bit is 0755 too; any other is 0644, unless
	// the folder's engine.json already gives the file a mode.
	Exec []string
	// FollowLinks lists a symbolic link as a regular file with its
	// target's content (the store holds regular files only; Pack then
	// writes the target's bytes under the link's name).
	FollowLinks bool
}

// treeFile is one file of a package folder.
type treeFile struct {
	src  string // the path to read (a link's target with FollowLinks)
	size int64
	mode fs.FileMode
}

// walkTree lists the files under dir by package-relative slash path, without
// engine.json at the top. Folders and regular files only, or links to
// regular files with follow, whose target is inside dir (a link to an
// absolute path or out of the folder is refused: it would pack a file of
// the packing machine that is not part of the package).
func walkTree(dir string, follow bool) (map[string]treeFile, error) {
	out := map[string]treeFile{}
	realDir, rerr := filepath.EvalSymlinks(dir)
	if rerr != nil {
		realDir = dir
	}
	err := filepath.WalkDir(dir, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." || de.IsDir() {
			return nil
		}
		if rel == ManifestName {
			return nil
		}
		if err := checkPath(rel); err != nil {
			return invalid("%v", err)
		}
		switch {
		case de.Type().IsRegular():
			fi, err := de.Info()
			if err != nil {
				return err
			}
			out[rel] = treeFile{src: p, size: fi.Size(), mode: fi.Mode()}
		case de.Type()&fs.ModeSymlink != 0:
			if !follow {
				target, _ := os.Readlink(p)
				return invalid("%s is a link (to %q): engine packages hold regular files only; give --follow-links to list it as a copy of its target", rel, target)
			}
			target, _ := os.Readlink(p)
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return invalid("%s: the link's target: %v", rel, err)
			}
			if inside, rerr := filepath.Rel(realDir, real); rerr != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) || filepath.IsAbs(inside) {
				return invalid("%s is a link to %q, outside the folder being packed; --follow-links copies only targets inside it (copy the file in if it belongs to the package)", rel, target)
			}
			fi, err := os.Stat(p)
			if err != nil {
				return invalid("%s: the link's target: %v", rel, err)
			}
			if !fi.Mode().IsRegular() {
				return invalid("%s is a link to something that is not a regular file", rel)
			}
			out[rel] = treeFile{src: p, size: fi.Size(), mode: fi.Mode()}
		default:
			return invalid("%s is not a regular file or folder", rel)
		}
		return nil
	})
	return out, err
}

// looseManifest reads an engine.json without its rules (its sha256 and
// sizes may be stale): for the names and modes it already gives.
func looseManifest(dir string) *manifest {
	b, err := readLimited(filepath.Join(dir, ManifestName), maxManifestBytes)
	if err != nil {
		return nil
	}
	var m manifest
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

// GenerateManifest returns the engine.json of the package folder dir:
// every file under a platform folder, tools/<platform>/ and lib/ listed with
// its sha256, size and mode. Files elsewhere at the top are refused.
func GenerateManifest(dir string, o ManifestOptions) ([]byte, error) {
	old := looseManifest(dir)
	m := manifest{Schema: 1, Engine: o.Engine, Build: o.Build, Runtime: o.Runtime}
	if old != nil {
		if m.Engine == "" {
			m.Engine = old.Engine
		}
		if m.Build == "" {
			m.Build = old.Build
		}
		if m.Runtime == "" && o.Image == "" {
			m.Runtime = old.Runtime
		}
		if o.Image == "" && old.Image != nil {
			o.Image = old.Image.Ref
		}
	}
	if m.Runtime == "" {
		m.Runtime = RuntimeProgram
		if o.Image != "" {
			m.Runtime = RuntimeContainer
		}
	}
	if m.Engine == "" || m.Build == "" {
		return nil, invalid("the engine and build names are needed (--engine, --build) when the folder has no engine.json naming them")
	}
	if m.Runtime == RuntimeContainer {
		m.Image = &manifestImage{Ref: o.Image}
	}
	for _, pat := range o.Exec {
		if _, err := path.Match(pat, ""); err != nil {
			return nil, invalid("--exec %q: %v", pat, err)
		}
	}
	oldMode := func(kind, plat, p string) string {
		if old == nil {
			return ""
		}
		group := old.Platforms
		if kind == "tool" {
			group = old.Tools
		}
		for _, f := range group[plat].Files {
			if f.Path == p {
				return f.Mode
			}
		}
		return ""
	}
	tree, err := walkTree(dir, o.FollowLinks)
	if err != nil {
		return nil, err
	}
	rels := make([]string, 0, len(tree))
	for rel := range tree {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	m.Platforms, m.Tools = map[string]manifestPlatform{}, map[string]manifestPlatform{}
	for _, rel := range rels {
		tf := tree[rel]
		sha, n, err := hashFile(tf.src)
		if err != nil {
			return nil, err
		}
		segs := strings.SplitN(rel, "/", 3)
		switch {
		case len(segs) == 1:
			return nil, invalid("%s: only engine.json may sit at the top of a package; programs go in a platform folder", rel)
		case segs[0] == "lib":
			m.Lib = append(m.Lib, manifestLib{Path: rel, SHA256: sha})
			continue
		case segs[0] == "tools" && len(segs) < 3:
			return nil, invalid("%s: tools go in tools/<platform>/", rel)
		}
		kind, plat, p := "program", segs[0], strings.Join(segs[1:], "/")
		group := m.Platforms
		if segs[0] == "tools" {
			kind, plat, p, group = "tool", segs[1], segs[2], m.Tools
		}
		mode := oldMode(kind, plat, p)
		if mode == "" {
			mode = "0644"
			if tf.mode&0o111 != 0 || matchAny(o.Exec, p) {
				mode = "0755"
			}
		}
		e := group[plat]
		e.Files = append(e.Files, File{Path: p, SHA256: sha, Size: n, Mode: mode})
		group[plat] = e
	}
	if m.Runtime == RuntimeContainer && len(m.Platforms) > 0 {
		return nil, invalid("runtime container lists no platform programs, but the folder has %s", strings.Join(sortedKeys(m.Platforms), ", "))
	}
	return encodeManifest(&m)
}

func matchAny(pats []string, p string) bool {
	for _, pat := range pats {
		if ok, _ := path.Match(pat, p); ok {
			return true
		}
		if ok, _ := path.Match(pat, path.Base(p)); ok {
			return true
		}
	}
	return false
}

// PackOptions are the choices of Pack.
type PackOptions struct {
	Gzip        bool
	FollowLinks bool // as in ManifestOptions
}

// PackResult is what Pack wrote.
type PackResult struct {
	Ref
	Files int   // files besides engine.json
	Bytes int64 // their total size
}

// packTime is every entry's modification time, so the same folder always
// makes the same archive.
var packTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// Pack writes the package folder dir to w as a tar archive (gzip-compressed
// with o.Gzip): engine.json first, then every listed file, each checked
// against its listed size and sha256 as it is written. The folder must hold
// exactly what its engine.json lists (as at import); a mismatch is an error
// and what was written to w is then not a usable archive.
func Pack(dir string, w io.Writer, o PackOptions) (PackResult, error) {
	var res PackResult
	mb, err := readLimited(filepath.Join(dir, ManifestName), maxManifestBytes)
	if err != nil {
		return res, invalid("%v", err)
	}
	m, err := parseManifest(mb)
	if err != nil {
		return res, err
	}
	res.Ref = Ref{m.Engine, m.Build}
	tree, err := walkTree(dir, o.FollowLinks)
	if err != nil {
		return res, err
	}
	type item struct {
		rel  string
		f    File
		lib  bool
		mode int64
	}
	var items []item
	for name, p := range m.Platforms {
		for _, f := range p.Files {
			items = append(items, item{rel: name + "/" + f.Path, f: f, mode: int64(f.Perm())})
		}
	}
	for name, p := range m.Tools {
		for _, f := range p.Files {
			items = append(items, item{rel: "tools/" + name + "/" + f.Path, f: f, mode: int64(f.Perm())})
		}
	}
	for _, l := range m.Lib {
		items = append(items, item{rel: l.Path, f: File{Path: l.Path, SHA256: l.SHA256, Size: -1}, lib: true, mode: 0o644})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	listed := map[string]bool{}
	var missing []string
	for _, it := range items {
		listed[it.rel] = true
		if _, ok := tree[it.rel]; !ok {
			missing = append(missing, it.rel)
		}
	}
	var extra []string
	for rel := range tree {
		if !listed[rel] {
			extra = append(extra, rel)
		}
	}
	sort.Strings(extra)
	switch {
	case len(missing) > 0:
		return res, invalid("listed in engine.json but missing: %s", strings.Join(first(missing, 5), ", "))
	case len(extra) > 0:
		return res, invalid("files not listed in engine.json: %s (run llm-scheduler engine manifest first)", strings.Join(first(extra, 5), ", "))
	}

	var zw *gzip.Writer
	out := w
	if o.Gzip {
		zw = gzip.NewWriter(w)
		out = zw
	}
	tw := tar.NewWriter(out)
	hdr := func(name string, size, mode int64) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: mode, ModTime: packTime, Format: tar.FormatPAX}
	}
	if err := tw.WriteHeader(hdr(ManifestName, int64(len(mb)), 0o644)); err != nil {
		return res, err
	}
	if _, err := tw.Write(mb); err != nil {
		return res, err
	}
	for _, it := range items {
		tf := tree[it.rel]
		if it.lib && tf.size > maxLibBytes {
			return res, invalid("lib %s is larger than %d bytes", it.rel, maxLibBytes)
		}
		if !it.lib && tf.size != it.f.Size {
			return res, fmt.Errorf("%w: %s is %d bytes, listed as %d (run llm-scheduler engine manifest)", ErrVerify, it.rel, tf.size, it.f.Size)
		}
		if err := packOne(tw, hdr(it.rel, tf.size, it.mode), tf.src, it.f.SHA256); err != nil {
			return res, fmt.Errorf("%s: %w", it.rel, err)
		}
		res.Files++
		res.Bytes += tf.size
	}
	if err := tw.Close(); err != nil {
		return res, err
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			return res, err
		}
	}
	return res, nil
}

func packOne(tw *tar.Writer, h *tar.Header, src, want string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(tw, sum), io.LimitReader(f, h.Size))
	if err != nil {
		return err
	}
	if n != h.Size {
		return errors.New("the file changed while it was read")
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return fmt.Errorf("%w: sha256 %s, listed as %s (run llm-scheduler engine manifest)", ErrVerify, got, want)
	}
	return nil
}

func first(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// SniffGzip reports whether b starts like a gzip stream.
func SniffGzip(b []byte) bool { return len(b) >= 2 && bytes.Equal(b[:2], []byte{0x1f, 0x8b}) }
