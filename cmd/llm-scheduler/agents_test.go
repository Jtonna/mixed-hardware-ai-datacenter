package main

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/harness"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

func TestLoadProgramsReportsWhyNothingIsServed(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{Defaults: config.DefaultDefaults()}
	if pr := loadPrograms(cfg, log); pr.Release != nil || !strings.Contains(pr.Err, "--programs-dir") {
		t.Fatalf("%+v", pr)
	}
	cfg.ProgramsDir = progtree.Write(t, t.TempDir(), progtree.Tree{Release: potluckRelease, Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{"linux-amd64-vulkan": {"llama-server": []byte("l"), "rpc-server": []byte("r")}}})
	pr := loadPrograms(cfg, log)
	if pr.Release == nil || pr.Err != "" {
		t.Fatalf("%+v", pr)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	harness.Cleanup()
	os.Exit(code)
}
