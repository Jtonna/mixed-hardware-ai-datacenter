package enginestore

import "testing"

// TestPlatformDigestForm pins PlatformDigest's form (platformdigest.go). The
// expected values were computed outside Go:
//
//	printf '["potluck-engine-platform-digest/1"]\n["platform","linux-x86_64","serve","<sha256 of hi>","2","0755"]\n' | sha256sum
//	printf '["potluck-engine-platform-digest/1"]\n["tools","linux-x86_64","probe","<sha256 of p>","1","0755"]\n' | sha256sum
func TestPlatformDigestForm(t *testing.T) {
	p := Package{Ref: Ref{"toy", "v1"}, Runtime: RuntimeProgram,
		Platforms: map[string][]File{"linux-x86_64": {
			{Path: "serve", SHA256: "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4", Size: 2, Mode: "0755"}}}, // "hi"
		Tools: map[string][]File{"linux-x86_64": {
			{Path: "probe", SHA256: "148de9c5a7a44d19e56cd9ae1a554bf67847afb0c58f6e12fa29ac7ddfca9940", Size: 1, Mode: "755"}}}, // "p"; "755" reads as 0755
	}
	if got, ok := PlatformDigest(p, "linux-x86_64"); !ok || got != "64b402397341373d944d9b864aab271fb7d86f6ed7f1e744805cf2b5be0e1f43" {
		t.Errorf("platform digest %s %v", got, ok)
	}
	if got := ToolsDigests(p)["linux-x86_64"]; got != "e1bc387104974f55581a7072adfcb0330c2e50637a9b432127c897ccaf9e17fa" {
		t.Errorf("tools digest %s", got)
	}
	if _, ok := PlatformDigest(p, "windows-arm64"); ok {
		t.Error("a digest for a platform the package lacks")
	}
	if d := DigestsOf(p); d.Build != BuildDigest(p) || d.Platforms["linux-x86_64"] == "" || d.Tools["linux-x86_64"] == "" {
		t.Errorf("DigestsOf %+v", d)
	}
}
