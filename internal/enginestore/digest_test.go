package enginestore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A build name does not pin bytes: a build that is not active (or that
// another build replaced as active) and not in use is removed, and a
// package with other bytes is imported under the same name. Both are
// keyless API writes (DELETE /api/engines/{engine}/{build}, POST
// /api/engines/import). BuildDigest tells the two apart; it is what an
// allowlist of programs must pin (scheduler/locallaunch.go).
func TestSameBuildNameOtherBytesAfterRemove(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := d.Get(ref)
	before := BuildDigest(pkg)
	// the same name with other bytes is refused while the build is there
	other := programPkg(t, "alpha", "b1")
	srv := []byte("SOMETHING ELSE")
	os.WriteFile(filepath.Join(other, "linux-x86_64-cuda", "engine-server"), srv, 0o755)
	writeManifest(t, other, map[string]any{
		"schema": 1, "engine": "alpha", "build": "b1", "runtime": "program",
		"platforms": map[string]any{"linux-x86_64-cuda": map[string]any{"files": []any{
			fileEntry("engine-server", srv, "0755"), fileEntry("bin/helper", []byte("helper"), "")}}},
		"tools": map[string]any{"linux-x86_64": map[string]any{"files": []any{fileEntry("probe-tool", []byte("tool-binary"), "0755")}}},
		"lib":   []any{map[string]any{"path": "lib/split.star", "sha256": sum([]byte("def plan(req, fleet): pass\n"))}},
	})
	if _, err := d.Import(other); !errors.Is(err, ErrExists) {
		t.Fatalf("other content under an existing build name: %v, want ErrExists", err)
	}
	// another build made active (POST /api/engines/{engine}/{build}/activate),
	// then removed: the same name takes the other bytes
	b2, err := d.Import(programPkg(t, "alpha", "b2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetActive(b2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Remove(ref, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Import(other); err != nil {
		t.Fatalf("re-import after the removal: %v", err)
	}
	pkg, _ = d.Get(ref)
	after := BuildDigest(pkg)
	if after == before {
		t.Fatal("the digest does not see the other bytes")
	}
	if again := BuildDigest(pkg); again != after {
		t.Fatal("the digest is not stable")
	}
}

// A keyless merge (POST /api/engines/import?merge=platform) adds a platform
// to a build in use without touching the files already there: the whole
// build's digest changes all the same, so an entry pinned before the merge
// no longer matches (the R4 pre-review's bypass, finding 1).
func TestBuildDigestSeesAMerge(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := d.Get(ref)
	before := BuildDigest(pkg)
	res, err := importBytes(d, mergeArchive(t, "zz-any"), ImportOptions{Merge: true})
	if err != nil || strings.Join(res.Added, ",") != "zz-any" {
		t.Fatalf("merge: %v %+v", err, res)
	}
	pkg, _ = d.Get(ref)
	if BuildDigest(pkg) == before {
		t.Fatal("a merged platform does not change the digest")
	}
}

// The digest's canonical form, fixed: this package's digest is the value
// below in every implementation (the API's per-build digest uses the same
// function). Each part of the package changes it; a mode left out reads
// as 0644; order in the maps and lists does not matter.
func TestBuildDigestCanonicalForm(t *testing.T) {
	base := func() Package {
		return Package{Ref: Ref{Engine: "llama", Build: "b1"}, Runtime: RuntimeProgram,
			Platforms: map[string][]File{
				"scheduler-linux-x86_64": {{Path: "llama-server", SHA256: strings.Repeat("ab", 32), Size: 10, Mode: "0755"},
					{Path: "lib/libggml.so", SHA256: strings.Repeat("cd", 32), Size: 20}},
				"linux-arm64": {{Path: "rpc-server", SHA256: strings.Repeat("ef", 32), Size: 30, Mode: "0755"}}},
			Tools: map[string][]File{"linux-x86_64": {{Path: "probe", SHA256: strings.Repeat("01", 32), Size: 4, Mode: "0755"}}},
			Lib:   map[string][]byte{"llama.star": []byte("def x(): pass\n")}}
	}
	const want = "a15b77a1c8e997ca63c4c56340d3d4b714d7be6c32859bda5d40fed9022d3723"
	if got := BuildDigest(base()); got != want {
		t.Fatalf("BuildDigest = %s, want %s (the canonical form changed: bump BuildDigestVersion)", got, want)
	}
	p := base()
	p.Platforms["scheduler-linux-x86_64"] = []File{p.Platforms["scheduler-linux-x86_64"][1], p.Platforms["scheduler-linux-x86_64"][0]}
	p.Platforms["scheduler-linux-x86_64"][0].Mode = "0644"
	p.Platforms["scheduler-linux-x86_64"][1].SHA256 = strings.ToUpper(p.Platforms["scheduler-linux-x86_64"][1].SHA256)
	if BuildDigest(p) != want {
		t.Fatal("file order, an explicit 0644 or upper-case hex changed the digest")
	}
	for name, mod := range map[string]func(*Package){
		"engine":        func(p *Package) { p.Engine = "llama2" },
		"build":         func(p *Package) { p.Build = "b2" },
		"runtime":       func(p *Package) { p.Runtime = RuntimeContainer },
		"image":         func(p *Package) { p.Image = "x@sha256:" + strings.Repeat("0", 64) },
		"platform file": func(p *Package) { p.Platforms["linux-arm64"][0].Size = 31 },
		"mode":          func(p *Package) { p.Platforms["linux-arm64"][0].Mode = "0700" },
		"new platform":  func(p *Package) { p.Platforms["zz-any"] = []File{{Path: "hook.so", SHA256: strings.Repeat("00", 32)}} },
		"tool":          func(p *Package) { p.Tools["linux-x86_64"][0].SHA256 = strings.Repeat("02", 32) },
		"tools key":     func(p *Package) { p.Tools["linux-arm64"] = p.Tools["linux-x86_64"] },
		"lib":           func(p *Package) { p.Lib["llama.star"] = []byte("def y(): pass\n") },
		"new lib":       func(p *Package) { p.Lib["more.star"] = nil },
		"path":          func(p *Package) { p.Platforms["linux-arm64"][0].Path = "bin/rpc-server" },
	} {
		p := base()
		mod(&p)
		if BuildDigest(p) == want {
			t.Errorf("%s: the digest did not change", name)
		}
	}
}
