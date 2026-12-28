package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// engine entry prints the allowlist entry of a build as the store's folder
// holds it, and the scheduler parses it back to the same pin.
func TestEngineCLI_Entry(t *testing.T) {
	src, store := filepath.Join(t.TempDir(), "pkg"), t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1", Platforms: map[string]map[string][]byte{
		"scheduler-test": {"bin/server": []byte("server")}, "linux-x86_64": {"rpc": []byte("rpc")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(store)
	ref, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs := runEngine(t, "entry", "toy", "b1", "--dir", store, "--platform", "scheduler-test")
	want, _ := scheduler.LocalEntry(st, ref, "scheduler-test")
	if code != 0 || strings.TrimSpace(out) != want || !strings.HasPrefix(want, "toy/b1@sha256:") {
		t.Fatalf("entry: %d %q %s, want %q", code, out, errs, want)
	}
	m, err := scheduler.ParseLocalEngines(strings.TrimSpace(out))
	if err != nil || len(m) != 1 || "toy/b1@"+m[ref] != want {
		t.Fatalf("parsed back: %v %v", m, err)
	}
	if code, _, errs := runEngine(t, "entry", "toy", "b1", "--dir", store, "--platform", "scheduler-other"); code != 1 || !strings.Contains(errs, "has no files for the platform scheduler-other") {
		t.Fatalf("other platform: %d %s", code, errs)
	}
	if code, _, errs := runEngine(t, "entry", "toy", "b9", "--dir", store); code != 1 || !strings.Contains(errs, "is not in the store") {
		t.Fatalf("missing build: %d %s", code, errs)
	}
	if code, _, _ := runEngine(t, "entry", "toy", "--dir", store); code != 2 {
		t.Fatalf("one name: %d", code)
	}
}
