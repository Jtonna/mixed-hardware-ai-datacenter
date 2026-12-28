package enginestore

import (
	"strings"
	"testing"
)

// The vector pins the record form (computed outside Go: python's
// json.dumps with separators (",", ":") and hashlib.sha256 over the
// records of the doc comment).
func TestPlatformDigestVector(t *testing.T) {
	const want = "9675849e9dcd28eebc426ed72aa04d540ed00f9ad501575bb2dfadf194bb012b"
	files := []File{
		{Path: "lib/libggml.so", SHA256: strings.Repeat("BB", 32), Size: 1 << 20}, // mode left out: 0644
		{Path: "bin/llama-server", SHA256: strings.Repeat("aa", 32), Size: 4096, Mode: "0755"},
	}
	p := Package{Ref: Ref{Engine: "llama", Build: "b1"}, Runtime: "program", Platforms: map[string][]File{"linux-x86_64": files}}
	got, ok := PlatformDigest(p, "linux-x86_64")
	if !ok || got != want {
		t.Fatalf("digest %q %v, want %q", got, ok, want)
	}
	// not the names, the tools, the library or another platform
	q := p
	q.Ref = Ref{Engine: "llama", Build: "b1-lib1234567"}
	q.Lib = map[string][]byte{"llama.star": []byte("def plan(req, fleet): pass\n")}
	q.Tools = map[string][]File{"linux-x86_64": {{Path: "fit", SHA256: strings.Repeat("cc", 32), Size: 1}}}
	q.Platforms = map[string][]File{"linux-x86_64": files, "linux-arm64": {{Path: "x", SHA256: strings.Repeat("dd", 32), Size: 1}}}
	if d, _ := PlatformDigest(q, "linux-x86_64"); d != want {
		t.Fatalf("a library-only build: %s, want %s", d, want)
	}
	// any byte of a file of the platform
	for name, f := range map[string]func(*File){
		"sha256": func(f *File) { f.SHA256 = strings.Repeat("ab", 32) },
		"size":   func(f *File) { f.Size++ },
		"mode":   func(f *File) { f.Mode = "0700" },
		"path":   func(f *File) { f.Path = "bin/llama-server2" },
	} {
		c := append([]File(nil), files...)
		f(&c[1])
		r := p
		r.Platforms = map[string][]File{"linux-x86_64": c}
		if d, _ := PlatformDigest(r, "linux-x86_64"); d == want {
			t.Errorf("a changed %s keeps the digest", name)
		}
	}
	if _, ok := PlatformDigest(p, "windows-arm64"); ok {
		t.Fatal("a digest for a platform the package lacks")
	}
}
