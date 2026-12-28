package enginestore

import "maps"

// The digests of every listed build are computed once, when the store
// lists the build (a scan, an import, a merge), and kept beside it in
// d.digests under d.mu: a list or a label check reads them instead of
// hashing every file list again. Every write of d.pkgs writes d.digests
// in the same hold of d.mu (swap, putDigests, publish, unlistUnlessActive).

// Digests are a build's digests: the whole build's (BuildDigest, the one
// value that names its bytes) and each platform's and tools platform's
// (PlatformDigest, ToolsDigests).
type Digests struct {
	Build     string
	Platforms map[string]string
	Tools     map[string]string
}

// DigestsOf computes p's digests.
func DigestsOf(p Package) Digests {
	return Digests{Build: BuildDigest(p), Platforms: PlatformDigests(p), Tools: ToolsDigests(p)}
}

// Digests returns the digests of a listed build (DigestsOf, computed when
// the store listed it); ok is false for a build it does not list.
func (d *Dir) Digests(ref Ref) (Digests, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	dg, ok := d.digests[ref]
	return cloneDigests(dg), ok
}

// getWithDigest is Get and the build's BuildDigest, read together.
func (d *Dir) getWithDigest(ref Ref) (Package, string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p, ok := d.pkgs[ref]
	if !ok {
		return Package{}, "", false
	}
	return clonePackage(p), d.digests[ref].Build, true
}

func digestsOfAll(pkgs map[Ref]Package) map[Ref]Digests {
	out := make(map[Ref]Digests, len(pkgs))
	for ref, p := range pkgs {
		out[ref] = DigestsOf(p)
	}
	return out
}

func cloneDigests(dg Digests) Digests {
	dg.Platforms, dg.Tools = maps.Clone(dg.Platforms), maps.Clone(dg.Tools)
	return dg
}
