package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// envToolsPlatform overrides the platform key of the tools a profile script
// probes with (tools/<platform>/ of an engine package); default the
// machine's own, for example linux-x86_64 (scheduler.DefaultToolsPlatform).
const envToolsPlatform = "LLM_SCHEDULER_TOOLS_PLATFORM"

// scriptDeps is what kind: script profiles run against: the engine store,
// the model files under modelsDir and the tools platform.
func scriptDeps(engines enginestore.Store, modelsDir, toolsPlatform string) scheduler.ScriptDeps {
	path := func(rel string) (string, bool) {
		if modelsDir == "" || rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\\") {
			return "", false
		}
		clean := filepath.Clean(filepath.FromSlash(rel))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return "", false
		}
		full := filepath.Join(modelsDir, clean)
		st, err := os.Stat(full)
		if err != nil || !st.Mode().IsRegular() {
			return "", false
		}
		return full, true
	}
	return scheduler.ScriptDeps{
		Engines:       engines,
		ToolsPlatform: toolsPlatform,
		FilePath:      path,
		FileSizeMiB: func(rel string) (int64, bool) {
			full, ok := path(rel)
			if !ok {
				return 0, false
			}
			st, err := os.Stat(full)
			if err != nil {
				return 0, false
			}
			return (st.Size() + (1<<20 - 1)) >> 20, true
		},
	}
}
