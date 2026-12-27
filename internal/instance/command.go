package instance

import (
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// The engines' launch settings from a validated config, and the display
// form of a command line. The command lines themselves are built by the
// profile's engine (internal/engine).

// OptionsFromConfig extracts engine.BuildOptions from a validated config.
func OptionsFromConfig(c *config.Config) engine.BuildOptions {
	return engine.BuildOptions{
		ServerBin:   c.Defaults.ServerBin,
		ModelsDir:   c.ModelsDir,
		LocalDevice: c.Defaults.LocalDevice,
		CacheRAMMiB: c.Defaults.CacheRAMMiB, CtxCheckpoints: c.Defaults.CtxCheckpoints,
		Checkpoints:     CheckpointOptionsFromConfig(c),
		HostDeviceFirst: c.Defaults.HostDeviceFirst,
	}
}

// CheckpointOptionsFromConfig extracts engine.CheckpointOptions from a validated config.
func CheckpointOptionsFromConfig(c *config.Config) engine.CheckpointOptions {
	return engine.CheckpointOptions{NearMinStep: c.Defaults.CheckpointNearMinStep, Device: c.Defaults.CtxCheckpointsDevice}
}

// HostOptionsFromConfig extracts engine.HostOptions from a validated config.
func HostOptionsFromConfig(c *config.Config) engine.HostOptions {
	return engine.HostOptions{NoMmap: c.Defaults.HostNoMmap, CacheRAMMiB: c.Defaults.NodeHostCacheRAMMiB, CtxCheckpoints: c.Defaults.CtxCheckpoints,
		Checkpoints: CheckpointOptionsFromConfig(c)}
}

// RenderCommand renders argv as the single string shown in /running. Words
// are joined by single spaces; a word containing anything beyond
// [A-Za-z0-9_@%+=:,./-] is single-quoted, so ordinary llama arguments such as
// "--rpc a:1,b:2" and "--ctx-size 8192" appear verbatim, as the hub's
// regexes (design A.1) require.
func RenderCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shellQuote(a)
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_@%+=:,./-", c) >= 0) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
