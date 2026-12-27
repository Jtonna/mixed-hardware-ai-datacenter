package main

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/api"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// The engine_import switch and the import limits (docs/engine-packages.md).
// They are environment settings of the scheduler's machine on purpose: the
// API is keyless on the LAN, so a switch the API could flip would guard
// nothing.
const (
	envEngineImport         = "LLM_SCHEDULER_ENGINE_IMPORT"                // on (default) | off
	envEngineImportMaxBytes = "LLM_SCHEDULER_ENGINE_IMPORT_MAX_BYTES"      // default 16 GiB
	envEngineImportMaxFiles = "LLM_SCHEDULER_ENGINE_IMPORT_MAX_FILES"      // default 10,000
	envEngineImportMaxFile  = "LLM_SCHEDULER_ENGINE_IMPORT_MAX_FILE_BYTES" // default 8 GiB
	envEngineImportMinFree  = "LLM_SCHEDULER_ENGINE_IMPORT_MIN_FREE_BYTES" // default 1 GiB
	envEngineImportTimeout  = "LLM_SCHEDULER_ENGINE_IMPORT_TIMEOUT"        // whole upload, default 60m
	envEngineImportIdle     = "LLM_SCHEDULER_ENGINE_IMPORT_IDLE_TIMEOUT"   // no byte received, default 2m
)

// engineImportSettings reads the switch and limits. A value that cannot be
// read turns import off (the switch) or keeps the default (a limit), and
// says so.
func engineImportSettings(getenv func(string) string, log *slog.Logger) api.EngineImport {
	var out api.EngineImport
	switch v := strings.ToLower(strings.TrimSpace(getenv(envEngineImport))); v {
	case "", "on":
	case "off":
		out.Off = true
	default:
		out.Off = true
		log.Error("engine import is off: the value is not on or off", "env", envEngineImport, "value", v)
	}
	num := func(env string) int64 {
		v := strings.TrimSpace(getenv(env))
		if v == "" {
			return 0
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			log.Error("engine import limit is not a positive whole number; the default is used", "env", env, "value", v)
			return 0
		}
		return n
	}
	out.Limits = enginestore.Limits{MaxBytes: num(envEngineImportMaxBytes), MaxFiles: int(num(envEngineImportMaxFiles)), MaxFileBytes: num(envEngineImportMaxFile),
		MinFreeBytes: num(envEngineImportMinFree)}.WithDefaults()
	dur := func(env string) time.Duration {
		v := strings.TrimSpace(getenv(env))
		if v == "" {
			return 0
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			log.Error("engine import timeout is not a positive duration (like 90s or 30m); the default is used", "env", env, "value", v)
			return 0
		}
		return d
	}
	out.Timeout, out.IdleTimeout = dur(envEngineImportTimeout), dur(envEngineImportIdle)
	out = out.WithDefaults()
	return out
}
