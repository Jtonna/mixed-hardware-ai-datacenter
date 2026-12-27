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
	path := func(rel string) (string, bool) { return modelFile(modelsDir, rel) }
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

// modelFile is the real path of the regular file rel names under
// modelsDir: a clean relative path (no absolute path, no "..", no
// backslash), every symbolic link resolved, and the result still inside the
// models folder (itself resolved). A link that points out of the folder, a
// folder or a missing file is refused.
func modelFile(modelsDir, rel string) (string, bool) {
	if modelsDir == "" || rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\\") {
		return "", false
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.VolumeName(clean) != "" {
		return "", false
	}
	root, err := filepath.EvalSymlinks(modelsDir)
	if err != nil {
		return "", false
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, clean))
	if err != nil {
		return "", false
	}
	if real, err = filepath.Abs(real); err != nil {
		return "", false
	}
	in, err := filepath.Rel(root, real)
	if err != nil || in == "." || in == ".." || strings.HasPrefix(in, ".."+string(filepath.Separator)) || filepath.IsAbs(in) {
		return "", false
	}
	st, err := os.Lstat(real)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	return real, true
}
