package enginestore

import "testing"

// TestPlatformDigestNamesOnlyTheFiles is what a script profile's measurement
// rows rely on (they are keyed by PlatformDigest, docs/script-profiles.md):
// two builds with the same platform files have the same digest whatever
// their names, libraries, tools or image, so a library-only new build keeps
// the rows; any change to a platform file (content, size, mode, path, one
// added) gives another digest, so different programs start fresh.
func TestPlatformDigestNamesOnlyTheFiles(t *testing.T) {
	const plat = "linux-x86_64"
	files := func() []File {
		return []File{
			{Path: "bin/serve", SHA256: "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4", Size: 2, Mode: "0755"},
			{Path: "lib/libx.so", SHA256: "148de9c5a7a44d19e56cd9ae1a554bf67847afb0c58f6e12fa29ac7ddfca9940", Size: 1},
		}
	}
	old := Package{Ref: Ref{"toy", "b1"}, Runtime: RuntimeProgram,
		Platforms: map[string][]File{plat: files()},
		Lib:       map[string][]byte{"toy.star": []byte("V = 1\n")}}
	repin := Package{Ref: Ref{"toy", "b2"}, Runtime: RuntimeProgram,
		Platforms: map[string][]File{plat: {files()[1], files()[0]}}, // listed in another order
		Tools:     map[string][]File{plat: {{Path: "probe", SHA256: "aa", Size: 1}}},
		Lib:       map[string][]byte{"toy.star": []byte("V = 2\n"), "more.star": []byte("W = 1\n")}}
	a, ok := PlatformDigest(old, plat)
	b, ok2 := PlatformDigest(repin, plat)
	if !ok || !ok2 || a != b {
		t.Fatalf("a library-only new build changed the digest: %s %v, %s %v", a, ok, b, ok2)
	}

	changes := map[string]func(f []File) []File{
		"content": func(f []File) []File { f[0].SHA256 = "00" + f[0].SHA256[2:]; return f },
		"size":    func(f []File) []File { f[0].Size = 3; return f },
		"mode":    func(f []File) []File { f[0].Mode = "0700"; return f },
		"path":    func(f []File) []File { f[0].Path = "bin/serve2"; return f },
		"a file":  func(f []File) []File { return append(f, File{Path: "bin/extra", SHA256: "bb", Size: 1}) },
		"removed": func(f []File) []File { return f[:1] },
	}
	for name, change := range changes {
		other := repin
		other.Platforms = map[string][]File{plat: change(files())}
		if d, _ := PlatformDigest(other, plat); d == a {
			t.Errorf("%s changed but the digest did not", name)
		}
	}
}
