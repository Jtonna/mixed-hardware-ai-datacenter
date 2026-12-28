package enginestore

import "testing"

// TestBuildDigestVector is the worked example of BuildDigest's frozen form
// (builddigest.go). The expected values were computed outside Go:
//
//	h() { printf '%s' "$1" | sha256sum | cut -c1-64; }
//	PD=$(printf 'serve\0%s\0002\0000755\n' "$(h hi)" | sha256sum | cut -c1-64)
//	TD=$(printf 'probe\0%s\0001\0000755\n' "$(h p)" | sha256sum | cut -c1-64)
//	LIB=$(printf 'x = 1\n' | sha256sum | cut -c1-64)
//	printf 'runtime\0program\nplatform\0linux-x86_64\0%s\ntools\0linux-x86_64\0%s\nlib\0split.star\0%s\n' \
//	    "$PD" "$TD" "$LIB" | sha256sum
//
// If this test fails, the form changed: every digest already recorded (the
// audit log, label files, allowlist entries) stops matching.
func TestBuildDigestVector(t *testing.T) {
	p := Package{
		Ref:     Ref{"toy", "v1"},
		Runtime: RuntimeProgram,
		Platforms: map[string][]File{"linux-x86_64": {
			{Path: "serve", SHA256: "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4", Size: 2, Mode: "0755"}}}, // "hi"
		Tools: map[string][]File{"linux-x86_64": {
			{Path: "probe", SHA256: "148de9c5a7a44d19e56cd9ae1a554bf67847afb0c58f6e12fa29ac7ddfca9940", Size: 1, Mode: "0755"}}}, // "p"
		Lib: map[string][]byte{"split.star": []byte("x = 1\n")},
	}
	d := DigestsOf(p)
	for name, c := range map[string][2]string{
		"platform": {d.Platforms["linux-x86_64"], "92bb521f45999fa97ca4ff6dbdf5505fdc6f0ad8bbcf2e7c95caa3cbef33b370"},
		"tools":    {d.Tools["linux-x86_64"], "9e14c126923dc9b155784f22ab9ed1020a74ef0dfdf02c3c244431e7fccf6886"},
		"build":    {d.Build, "c0468904cd2c3cb5ec691391a1e32786a31ce073f98bb87ed126fdb69afca3cf"},
		"func":     {BuildDigest(p), "c0468904cd2c3cb5ec691391a1e32786a31ce073f98bb87ed126fdb69afca3cf"},
	} {
		if c[0] != c[1] {
			t.Errorf("%s digest %s, want %s", name, c[0], c[1])
		}
	}
	// the name is not part of it
	p.Ref = Ref{"other", "name"}
	if BuildDigest(p) != d.Build {
		t.Error("the digest depends on the name")
	}
}
