package enginestore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A build name does not pin bytes: a build that is not active (or that
// another build replaced as active) and not in use is removed, and a
// package with other bytes is imported under the same name. Both are
// keyless API writes (DELETE /api/engines/{engine}/{build}, POST
// /api/engines/import). PlatformDigest tells the two apart; it is what an
// allowlist of programs must pin (scheduler/locallaunch.go).
func TestSameBuildNameOtherBytesAfterRemove(t *testing.T) {
	d := Open(t.TempDir())
	ref, err := d.Import(programPkg(t, "alpha", "b1"))
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := d.Get(ref)
	before, ok := PlatformDigest(pkg, "linux-x86_64-cuda")
	if !ok {
		t.Fatal("no digest")
	}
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
	after, _ := PlatformDigest(pkg, "linux-x86_64-cuda")
	if after == before {
		t.Fatal("the digest does not see the other bytes")
	}
	if again, _ := PlatformDigest(pkg, "linux-x86_64-cuda"); again != after {
		t.Fatal("the digest is not stable")
	}
	if _, ok := PlatformDigest(pkg, "windows-arm64"); ok {
		t.Fatal("a digest for a platform the package lacks")
	}
}
