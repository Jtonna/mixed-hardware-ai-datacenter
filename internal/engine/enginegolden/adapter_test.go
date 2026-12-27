package enginegolden

// The adapter: the only place the harness names the code under test. When
// that code moves, this file follows it; the goldens do not change.
//
// Each function calls the code the way the scheduler does: through the
// profile's engine (engine.For) and the engine package's helpers.

import (
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

type (
	buildOptions = engine.BuildOptions
	hostOptions  = engine.HostOptions
)

func optionsFromConfig(c *config.Config) buildOptions { return instance.OptionsFromConfig(c) }

func hostOptionsFromConfig(c *config.Config) hostOptions { return instance.HostOptionsFromConfig(c) }

// buildArgs: scheduler lifecycle.go (StartSpec.Build) and snapshot.go.
func buildArgs(p core.Profile, pl core.Placement, port int, o buildOptions) ([]string, error) {
	return engine.For(p).LaunchArgs(p, pl, port, o)
}

func renderCommand(argv []string) string { return instance.RenderCommand(argv) }

// childEnv: scheduler lifecycle.go (StartSpec.Env) and projection.go.
func childEnv(p core.Profile, pl core.Placement) []string { return engine.For(p).ChildEnv(p, pl) }

// hostLaunchArgs: scheduler hostnode.go hostSpec.
func hostLaunchArgs(p core.Profile, o hostOptions) []string {
	return engine.HostLaunchArgs(engine.For(p), p, o)
}

// wantHostDeviceLast: scheduler deviceorder.go outputHostOf.
func wantHostDeviceLast(p core.Profile, settingFirst bool) bool {
	return engine.WantHostDeviceLast(engine.For(p), p, settingFirst)
}

// localDeviceLast: scheduler deviceorder.go withDeviceOrder, outputHostOf.
func localDeviceLast(p core.Profile, pl core.Placement, o buildOptions) bool {
	return engine.LocalDeviceLast(engine.For(p), p, pl, o)
}

// deviceOrder: scheduler projection.go projectionInput.
func deviceOrder(p core.Profile, pl core.Placement, o buildOptions) []int {
	return engine.DeviceOrder(engine.For(p), p, pl, o)
}

// projectArgs: scheduler projection.go projectionInput.
func projectArgs(p core.Profile, pl core.Placement, o buildOptions, bin string) ([]string, []string, error) {
	return engine.ProjectArgs(engine.For(p), p, pl, o, bin)
}

// projectArgsHosted: scheduler projection.go projectionInput.
func projectArgsHosted(p core.Profile, pl core.Placement, host int, hostLast, noMmap bool, o buildOptions, bin string) ([]string, []string, []int, error) {
	return engine.ProjectArgsHosted(engine.For(p), p, pl, host, hostLast, noMmap, o, bin)
}

// splitFractions: scheduler engine.go splitFractionsOf.
func splitFractions(p core.Profile, pl core.Placement) []float64 {
	return engine.SplitFractions(engine.For(p), p, pl)
}

// loadTimeout is the load allowance of p on pl (scheduler lifecycle.go:
// RemoteShares, then EffectiveLoadTimeout), with the shares it used.
func loadTimeout(p core.Profile, pl core.Placement, commandDefault time.Duration, fileBytes int64, link func(core.NodeID) float64) ([]instance.NodeShare, time.Duration) {
	shares := instance.RemoteShares(engine.SplitFractions(engine.For(p), p, pl), pl, link)
	return shares, instance.EffectiveLoadTimeout(p, commandDefault, fileBytes, shares)
}
