package enginestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ManifestName is the description file at the top of a package.
const ManifestName = "engine.json"

const (
	maxManifestBytes = 4 << 20
	maxLibBytes      = 1 << 20
	maxPathLen       = 240
)

var (
	shaRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digestRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$`)
)

type manifestPlatform struct {
	Files []File `json:"files"`
}

type manifestImage struct {
	Ref string `json:"ref"`
}

type manifestLib struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// manifest is engine.json.
type manifest struct {
	Schema    int                         `json:"schema"`
	Engine    string                      `json:"engine"`
	Build     string                      `json:"build"`
	Runtime   string                      `json:"runtime"`
	Platforms map[string]manifestPlatform `json:"platforms"`
	Image     *manifestImage              `json:"image"`
	Tools     map[string]manifestPlatform `json:"tools"`
	Lib       []manifestLib               `json:"lib"`
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// parseManifest reads engine.json strictly: unknown fields, trailing data and
// every rule of the contract are errors. Modes are filled in.
func parseManifest(b []byte) (*manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var m manifest
	if err := dec.Decode(&m); err != nil {
		return nil, invalid("engine.json: %v", err)
	}
	if dec.More() {
		return nil, invalid("engine.json: trailing data after the object")
	}
	if m.Schema != 1 {
		return nil, invalid("schema %d is not supported (want 1)", m.Schema)
	}
	if !ValidName(m.Engine) {
		return nil, invalid("engine name %q is not valid", m.Engine)
	}
	if !ValidName(m.Build) {
		return nil, invalid("build name %q is not valid", m.Build)
	}
	switch m.Runtime {
	case RuntimeProgram:
		if len(m.Platforms) == 0 {
			return nil, invalid("runtime program needs at least one platform")
		}
		if m.Image != nil {
			return nil, invalid("runtime program must not have an image")
		}
	case RuntimeContainer:
		ref := ""
		if m.Image != nil {
			ref = m.Image.Ref
		}
		if !digestRe.MatchString(ref) {
			return nil, invalid("image ref %q must be a digest reference (name@sha256:<64 hex>); tags are refused", ref)
		}
		if len(m.Platforms) != 0 {
			return nil, invalid("runtime container must not list platform programs")
		}
	default:
		return nil, invalid("runtime %q is not program or container", m.Runtime)
	}
	seen := map[string]bool{}
	for _, group := range []struct {
		kind  string
		plats map[string]manifestPlatform
	}{{"platform", m.Platforms}, {"tools platform", m.Tools}} {
		for name, p := range group.plats {
			if !ValidName(name) {
				return nil, invalid("%s name %q is not valid", group.kind, name)
			}
			if group.kind == "platform" && (name == "lib" || name == "tools") {
				return nil, invalid("platform name %q is reserved", name)
			}
			if len(p.Files) == 0 {
				return nil, invalid("%s %s lists no files", group.kind, name)
			}
			for i := range p.Files {
				f := &p.Files[i]
				if err := checkFile(f); err != nil {
					return nil, invalid("%s %s: %v", group.kind, name, err)
				}
				key := group.kind + "\x00" + name + "\x00" + f.Path
				if seen[key] {
					return nil, invalid("%s %s lists %s twice", group.kind, name, f.Path)
				}
				seen[key] = true
			}
		}
	}
	libSeen := map[string]bool{}
	for _, l := range m.Lib {
		if err := checkPath(l.Path); err != nil {
			return nil, invalid("lib: %v", err)
		}
		if !strings.HasPrefix(l.Path, "lib/") || !strings.HasSuffix(l.Path, ".star") || len(l.Path) == len("lib/.star") {
			return nil, invalid("lib file %q must be lib/<name>.star", l.Path)
		}
		if !shaRe.MatchString(l.SHA256) {
			return nil, invalid("lib file %s: sha256 must be 64 lowercase hex digits", l.Path)
		}
		if libSeen[l.Path] {
			return nil, invalid("lib lists %s twice", l.Path)
		}
		libSeen[l.Path] = true
	}
	return &m, nil
}

func checkFile(f *File) error {
	if err := checkPath(f.Path); err != nil {
		return err
	}
	if !shaRe.MatchString(f.SHA256) {
		return fmt.Errorf("%s: sha256 must be 64 lowercase hex digits", f.Path)
	}
	if f.Size < 0 {
		return fmt.Errorf("%s: negative size", f.Path)
	}
	if f.Mode == "" {
		f.Mode = "0644"
	}
	n, err := strconv.ParseUint(f.Mode, 8, 32)
	if err != nil || n > 0o777 {
		return fmt.Errorf("%s: mode %q must be octal between 0000 and 0777", f.Path, f.Mode)
	}
	return nil
}

// checkPath refuses anything but a clean relative slash path inside the package.
func checkPath(p string) error {
	if p == "" || len(p) > maxPathLen {
		return fmt.Errorf("path %q is empty or too long", p)
	}
	if strings.ContainsAny(p, "\\:") || strings.HasPrefix(p, "/") {
		return fmt.Errorf("path %q must be a relative path with forward slashes", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("path %q has a control character", p)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("path %q escapes or is not clean", p)
		}
	}
	return nil
}

// diskPath is where a listed file lives under a package root.
func diskPath(root, kind, platform, p string) string {
	switch kind {
	case "program":
		return filepath.Join(root, platform, filepath.FromSlash(p))
	case "tool":
		return filepath.Join(root, "tools", platform, filepath.FromSlash(p))
	}
	return filepath.Join(root, filepath.FromSlash(p)) // lib: p already starts with lib/
}

func hashReader(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func hashFile(path string) (string, int64, error) {
	return hashFileCtx(context.Background(), path)
}

// hashFileCtx is hashFile that stops when ctx ends.
func hashFileCtx(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return hashReader(ctxReader{ctx, f})
}

// loadPackage reads root/engine.json and verifies the whole tree against it:
// every listed file exists, is a regular file and matches its size and
// sha256, and no other file is present. Every file is hashed.
func loadPackage(root string) (Package, error) {
	pkg, _, _, err := loadPackageStamped(root, nil)
	return pkg, err
}

// loadPackageStamped is loadPackage that may trust a stamp (stamp.go): prior
// returns, for the package and the sha256 of its engine.json, what an earlier
// full verification recorded, or nil. A program or tool file whose size and
// modification time match its stamp under the same listed sha256 is not
// hashed again. It returns the engine.json's sha256 and the stamps of every
// program and tool file as verified now.
func loadPackageStamped(root string, prior func(Ref, string) map[string]stampItem) (Package, string, map[string]stampItem, error) {
	return loadPackageStampedCtx(context.Background(), root, prior)
}

// loadPackageStampedCtx is loadPackageStamped that stops hashing when ctx
// ends (an import's verification: its request may go away or time out).
func loadPackageStampedCtx(ctx context.Context, root string, prior func(Ref, string) map[string]stampItem) (Package, string, map[string]stampItem, error) {
	var zero Package
	b, err := readLimited(filepath.Join(root, ManifestName), maxManifestBytes)
	if err != nil {
		return zero, "", nil, invalid("%v", err)
	}
	m, err := parseManifest(b)
	if err != nil {
		return zero, "", nil, err
	}
	manifestSHA := shaHex(b)
	var trusted map[string]stampItem
	if prior != nil {
		trusted = prior(Ref{m.Engine, m.Build}, manifestSHA)
	}
	stamps := map[string]stampItem{}
	listed := map[string]bool{ManifestName: true}
	mark := func(kind, plat string, f File) error {
		dp := diskPath(root, kind, plat, f.Path)
		rel, _ := filepath.Rel(root, dp)
		rel = filepath.ToSlash(rel)
		listed[rel] = true
		var was *stampItem
		if s, ok := trusted[rel]; ok {
			was = &s
		}
		st, err := verifyOne(ctx, dp, f.Path, f.SHA256, f.Size, was)
		if err != nil {
			return err
		}
		stamps[rel] = st
		return nil
	}
	pkg := Package{Ref: Ref{m.Engine, m.Build}, Runtime: m.Runtime, Lib: map[string][]byte{},
		Platforms: map[string][]File{}, Tools: map[string][]File{}}
	if m.Image != nil {
		pkg.Image = m.Image.Ref
	}
	for _, name := range sortedKeys(m.Platforms) {
		for _, f := range m.Platforms[name].Files {
			if err := mark("program", name, f); err != nil {
				return zero, "", nil, err
			}
		}
		pkg.Platforms[name] = append([]File(nil), m.Platforms[name].Files...)
	}
	for _, name := range sortedKeys(m.Tools) {
		for _, f := range m.Tools[name].Files {
			if err := mark("tool", name, f); err != nil {
				return zero, "", nil, err
			}
		}
		pkg.Tools[name] = append([]File(nil), m.Tools[name].Files...)
	}
	for _, l := range m.Lib {
		listed[l.Path] = true
		src, err := readLimited(diskPath(root, "lib", "", l.Path), maxLibBytes)
		if err != nil {
			return zero, "", nil, invalid("lib %s: %v", l.Path, err)
		}
		sum := sha256.Sum256(src)
		if hex.EncodeToString(sum[:]) != l.SHA256 {
			return zero, "", nil, fmt.Errorf("%w: lib %s: sha256 mismatch", ErrVerify, l.Path)
		}
		pkg.Lib[strings.TrimPrefix(l.Path, "lib/")] = src
	}
	// nothing unlisted may be present: what is served is what was verified
	var extra []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if !d.Type().IsRegular() {
			extra = append(extra, rel+" (not a regular file)")
		} else if !listed[rel] {
			extra = append(extra, rel)
		}
		return nil
	})
	if err != nil {
		return zero, "", nil, invalid("%v", err)
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		if len(extra) > 5 {
			extra = extra[:5]
		}
		return zero, "", nil, invalid("files not listed in engine.json: %s", strings.Join(extra, ", "))
	}
	return pkg, manifestSHA, stamps, nil
}

func sortedKeys(m map[string]manifestPlatform) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func readLimited(path string, limit int64) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if fi.Size() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), limit)
	}
	return os.ReadFile(path)
}

// verifyOne checks one listed file's type, size and sha256 and returns its
// stamp. When was (an earlier full check's stamp) matches the file's size and
// modification time and the listed sha256, the file is not hashed again.
func verifyOne(ctx context.Context, dp, name, sha string, size int64, was *stampItem) (stampItem, error) {
	fi, err := os.Lstat(dp)
	if err != nil {
		if os.IsNotExist(err) {
			return stampItem{}, invalid("%s is listed but missing", name)
		}
		return stampItem{}, invalid("%s: %v", name, err)
	}
	if !fi.Mode().IsRegular() {
		return stampItem{}, invalid("%s is not a regular file", name)
	}
	if fi.Size() != size {
		return stampItem{}, fmt.Errorf("%w: %s is %d bytes, listed as %d", ErrVerify, name, fi.Size(), size)
	}
	now := stampItem{Size: fi.Size(), ModNano: fi.ModTime().UnixNano(), SHA256: sha}
	if was != nil && *was == now {
		return now, nil
	}
	hashedFiles.Add(1)
	got, _, err := hashFileCtx(ctx, dp)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return stampItem{}, ctxErr
		}
		return stampItem{}, invalid("%s: %v", name, err)
	}
	if got != sha {
		return stampItem{}, fmt.Errorf("%w: %s has sha256 %s, listed as %s", ErrVerify, name, got, sha)
	}
	return now, nil
}
