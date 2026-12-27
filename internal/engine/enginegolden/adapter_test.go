package enginegolden

// The adapter: the only place the harness names the code under test. When
// that code moves, this file follows it; the goldens do not change.

import (
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

type (
	buildOptions = instance.BuildOptions
	hostOptions  = instance.HostOptions
)

func optionsFromConfig(c *config.Config) buildOptions { return instance.OptionsFromConfig(c) }

func hostOptionsFromConfig(c *config.Config) hostOptions { return instance.HostOptionsFromConfig(c) }

func buildArgs(p core.Profile, pl core.Placement, port int, o buildOptions) ([]string, error) {
	return instance.BuildArgs(p, pl, port, o)
}

func renderCommand(argv []string) string { return instance.RenderCommand(argv) }

func childEnv(p core.Profile, pl core.Placement) []string { return instance.ChildEnvOverrides(p, pl) }

func hostLaunchArgs(p core.Profile, o hostOptions) []string { return instance.HostLaunchArgs(p, o) }

func wantHostDeviceLast(p core.Profile, settingFirst bool) bool {
	return instance.WantHostDeviceLast(p, settingFirst)
}

func localDeviceLast(p core.Profile, pl core.Placement, o buildOptions) bool {
	return instance.LocalDeviceLast(p, pl, o)
}

func deviceOrder(p core.Profile, pl core.Placement, o buildOptions) []int {
	return instance.DeviceOrder(p, pl, o)
}

func projectArgs(p core.Profile, pl core.Placement, o buildOptions, bin string) ([]string, []string, error) {
	return instance.ProjectArgs(p, pl, o, bin)
}

func projectArgsHosted(p core.Profile, pl core.Placement, host int, hostLast, noMmap bool, o buildOptions, bin string) ([]string, []string, []int, error) {
	return instance.ProjectArgsHosted(p, pl, host, hostLast, noMmap, o, bin)
}

func splitFractions(p core.Profile, pl core.Placement) []float64 {
	return instance.SplitFractions(p, pl)
}

// loadTimeout is the load allowance of p on pl (scheduler lifecycle.go:
// RemoteShares, then EffectiveLoadTimeout), with the shares it used.
func loadTimeout(p core.Profile, pl core.Placement, commandDefault time.Duration, fileBytes int64, link func(core.NodeID) float64) ([]instance.NodeShare, time.Duration) {
	shares := instance.RemoteShares(p, pl, link)
	return shares, instance.EffectiveLoadTimeout(p, commandDefault, fileBytes, shares)
}
