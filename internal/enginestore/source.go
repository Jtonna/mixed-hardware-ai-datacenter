package enginestore

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Source is somewhere a package can come from. Materialize writes the
// package tree (engine.json and its files) into dir, which is new and empty.
// The store verifies what arrived; a source is not trusted.
type Source interface {
	Describe() string
	Materialize(ctx context.Context, dir string) error
}

// GitHubRelease is a release of a repository named in settings. Only the
// interface exists in this step: nothing implements it yet.
type GitHubRelease interface {
	Source
	Repository() string // "owner/name"
	Tag() string
}

// LocalFolder is a package folder on the machine Potluck runs on.
type LocalFolder string

func (l LocalFolder) Describe() string { return "folder " + string(l) }

// Materialize copies the folder as it is; links and special files are refused.
func (l LocalFolder) Materialize(ctx context.Context, dst string) error {
	src := string(l)
	if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
		return invalid("%s is not a folder", src)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			return copyFile(p, target)
		}
		return invalid("%s is not a regular file or folder", filepath.ToSlash(rel))
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Import adds the package in a local folder to the store.
func (d *Dir) Import(dir string) (Ref, error) {
	return d.ImportFrom(context.Background(), LocalFolder(dir))
}

// ImportFrom copies a package from src into a staging folder inside the
// store, verifies every file there, and only then moves it into place with
// one rename, so a reader never sees a half-written package. The first build
// imported for an engine becomes its active build; later ones do not.
func (d *Dir) ImportFrom(ctx context.Context, src Source) (Ref, error) {
	if d.root == "" {
		return Ref{}, ErrNoRoot
	}
	d.importMu.Lock()
	defer d.importMu.Unlock()
	if err := os.MkdirAll(d.root, storeDirMode); err != nil {
		return Ref{}, err
	}
	stage, err := os.MkdirTemp(d.root, stagingPrefix)
	if err != nil {
		return Ref{}, err
	}
	defer os.RemoveAll(stage)
	if err := src.Materialize(ctx, stage); err != nil {
		return Ref{}, fmt.Errorf("import from %s: %w", src.Describe(), err)
	}
	pkg, manifestSHA, stamps, err := loadPackageStamped(stage, nil) // every file hashed
	if err != nil {
		return Ref{}, fmt.Errorf("import from %s: %w", src.Describe(), err)
	}
	if err := ctx.Err(); err != nil {
		return Ref{}, err
	}
	if err := applyModes(stage, pkg); err != nil {
		return Ref{}, err
	}
	final := d.pkgRoot(pkg.Ref)
	if _, err := os.Lstat(final); err == nil {
		return Ref{}, fmt.Errorf("%w: %s", ErrExists, pkg.Ref)
	}
	if err := os.MkdirAll(filepath.Dir(final), storeDirMode); err != nil {
		return Ref{}, err
	}
	if err := os.Rename(stage, final); err != nil {
		return Ref{}, err
	}
	// The rename keeps sizes and modification times; a file that differs
	// anyway is hashed again at the next open.
	_ = d.writeStamp(pkg.Ref, manifestSHA, stamps) // best effort (stamp.go)
	d.seedStamps(pkg.Ref, stamps)
	d.dropLabels(pkg.Ref) // a new build starts with none (labels.go)
	d.publish(pkg)
	return pkg.Ref, nil
}

// publish makes an imported package visible to readers.
func (d *Dir) publish(pkg Package) {
	dg := DigestsOf(pkg)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pkgs[pkg.Ref], d.digests[pkg.Ref] = pkg, dg
	if b, has := d.active[pkg.Engine]; !has || d.danglingLocked(pkg.Engine, b) {
		// best effort: the package is in; the operator can set the active build again
		_ = d.setActiveLocked(pkg.Ref)
	}
}

// applyModesWhere is applyModes for the files where keep(top, rel) holds:
// top is the platform ("<plat>" or "tools/<plat>"), rel the package path.
func applyModesWhere(root string, p Package, keep func(top, rel string) bool) error {
	for plat, files := range p.Platforms {
		for _, f := range files {
			if keep(plat, plat+"/"+f.Path) {
				if err := os.Chmod(diskPath(root, "program", plat, f.Path), f.Perm()); err != nil {
					return err
				}
			}
		}
	}
	for plat, files := range p.Tools {
		for _, f := range files {
			if keep("tools/"+plat, "tools/"+plat+"/"+f.Path) {
				if err := os.Chmod(diskPath(root, "tool", plat, f.Path), f.Perm()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// applyModes sets each listed file's mode as engine.json says.
func applyModes(root string, p Package) error {
	for plat, files := range p.Platforms {
		for _, f := range files {
			if err := os.Chmod(diskPath(root, "program", plat, f.Path), f.Perm()); err != nil {
				return err
			}
		}
	}
	for plat, files := range p.Tools {
		for _, f := range files {
			if err := os.Chmod(diskPath(root, "tool", plat, f.Path), f.Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}
