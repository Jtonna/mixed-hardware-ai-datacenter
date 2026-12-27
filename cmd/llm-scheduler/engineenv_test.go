package main

import (
	"bytes"
	"log/slog"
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
