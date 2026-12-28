package enginestore

import (
	"strings"
	"testing"
)

// Beside TestBuildDigestSeesAMerge: a keyless merge (POST
// /api/engines/import?merge=platform) adds a platform
// to a build in use without touching the files already there: the whole
// build's digest changes all the same, so an allowlist entry pinned before
// the merge no longer matches (the R4 pre-review's bypass, finding 1). A
// re-import of other bytes under the name changes it too
// (TestSameBuildNameOtherBytesAfterRemove shows the store allows that).
func TestBuildDigestSeesAMergeAndOtherBytes(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := d.Get(ref)
	before := BuildDigest(pkg)
	if BuildDigest(pkg) != before {
		t.Fatal("the digest is not stable")
	}
	res, err := importBytes(d, mergeArchive(t, "zz-any"), ImportOptions{Merge: true})
	if err != nil || strings.Join(res.Added, ",") != "zz-any" {
		t.Fatalf("merge: %v %+v", err, res)
	}
	pkg, _ = d.Get(ref)
	if BuildDigest(pkg) == before {
		t.Fatal("a merged platform does not change the digest")
	}
	for name, mod := range map[string]func(*Package){
		"tool": func(p *Package) {
			p.Tools = map[string][]File{"linux-x86_64": {{Path: "x", SHA256: strings.Repeat("0", 64)}}}
		},
		"lib": func(p *Package) { p.Lib = map[string][]byte{"other.star": []byte("y = 2\n")} },
		"mode": func(p *Package) {
			fs := append([]File(nil), p.Platforms["linux-x86_64-cuda"]...)
			fs[0].Mode = "0700"
			p.Platforms["linux-x86_64-cuda"] = fs
		},
		"runtime": func(p *Package) { p.Runtime = RuntimeContainer },
	} {
		q := pkg
		q.Platforms = map[string][]File{}
		for k, v := range pkg.Platforms {
			q.Platforms[k] = v
		}
		mod(&q)
		if BuildDigest(q) == BuildDigest(pkg) {
			t.Errorf("%s: the digest did not change", name)
		}
	}
}
