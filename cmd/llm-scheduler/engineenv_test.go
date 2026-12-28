package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/api"
)

func TestEngineImportSettings(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	got := engineImportSettings(env(nil), log)
	if got.Off || got.Timeout != api.DefaultEngineImportTimeout || got.IdleTimeout != api.DefaultEngineImportIdle || got.Limits.MinFreeBytes != 1<<30 {
		t.Fatalf("defaults: %+v", got)
	}
	got = engineImportSettings(env(map[string]string{envEngineImport: "off", envEngineImportTimeout: "90s", envEngineImportIdle: "15s"}), log)
	if !got.Off || got.Timeout != 90*time.Second || got.IdleTimeout != 15*time.Second {
		t.Fatalf("set: %+v", got)
	}
	got = engineImportSettings(env(map[string]string{envEngineImport: "maybe", envEngineImportIdle: "soon"}), log)
	if !got.Off || got.IdleTimeout != api.DefaultEngineImportIdle || !strings.Contains(logs.String(), envEngineImportIdle) {
		t.Fatalf("bad values: %+v %s", got, logs.String())
	}
}

// docs/script-profiles.md keeps its table of the script and engine store
// settings (491ed6c dropped it by mistake): every name this binary reads
// for them, and the plan view's section.
func TestScriptSettingsDocumented(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "script-profiles.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, want := range []string{
		"## Seeing it", "## Settings and environment", "`defaults.images_request_timeout`",
		"`" + envEnginesDir + "`", "`" + envToolsPlatform + "`", "`" + envEngineImport + "`",
		"`" + envEngineImportMaxBytes + "`",
		"`_" + strings.TrimPrefix(envEngineImportMaxFiles, envEngineImport+"_") + "`",
		"`_" + strings.TrimPrefix(envEngineImportMaxFile, envEngineImport+"_") + "`",
		"`_" + strings.TrimPrefix(envEngineImportMinFree, envEngineImport+"_") + "`",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/script-profiles.md does not name %s", want)
		}
	}
}
