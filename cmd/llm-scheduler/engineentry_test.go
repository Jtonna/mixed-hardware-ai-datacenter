package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// engine entry prints the allowlist entry of the operator's own package,
// offline (R4 pre-review finding 5): from a package folder or its archive,
// verified as an import verifies it, never from a store or an API; the
// scheduler, once the same package is imported, parses it back to the pin
// its store holds. A package whose files do not match its engine.json is
// refused.
func TestEngineCLI_Entry(t *testing.T) {
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1", Platforms: map[string]map[string][]byte{
		"scheduler-test": {"bin/server": []byte("server")}, "linux-x86_64": {"rpc": []byte("rpc")}}}); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(t.TempDir(), "toy.tar.gz")
	if code, _, errs := runEngine(t, "pack", src, "-o", arch); code != 0 {
		t.Fatalf("pack: %s", errs)
	}
	st := enginestore.Open(t.TempDir())
	ref, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := scheduler.LocalEntry(st, ref, "scheduler-test")
	for _, pkg := range []string{src, arch} {
		code, out, errs := runEngine(t, "entry", pkg, "--platform", "scheduler-test")
		if code != 0 || strings.TrimSpace(out) != want || !strings.HasPrefix(want, "toy/b1@sha256:") {
			t.Fatalf("entry %s: %d %q %s, want %q", pkg, code, out, errs, want)
		}
		m, err := scheduler.ParseLocalEngines(strings.TrimSpace(out))
		if err != nil || len(m) != 1 || "toy/b1@"+m[ref] != want {
			t.Fatalf("parsed back: %v %v", m, err)
		}
	}
	if code, _, errs := runEngine(t, "entry", src, "--platform", "scheduler-other"); code != 1 || !strings.Contains(errs, "has no files for the platform scheduler-other") {
		t.Fatalf("other platform: %d %s", code, errs)
	}
	os.WriteFile(filepath.Join(src, "scheduler-test", "bin", "server"), []byte("swapped"), 0o755)
	if code, _, errs := runEngine(t, "entry", src, "--platform", "scheduler-test"); code != 1 {
		t.Fatalf("a package whose files do not match engine.json: %d %s", code, errs)
	}
	if code, _, _ := runEngine(t, "entry", "toy", "b1"); code != 2 {
		t.Fatalf("two arguments: %d", code)
	}
}
