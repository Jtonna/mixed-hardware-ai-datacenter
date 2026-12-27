// Package llama is the llama.cpp engine: llama-server started by the
// scheduler (with RPC workers for a split load), llama-server hosted on a
// node by its agent, and llama-fit-params for memory projections. The
// code was moved here from internal/instance unchanged (engine seam step
// 1a); error texts keep their "instance:" prefix.
package llama

import (
	"context"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// HealthPath is llama-server's readiness path.
const HealthPath = "/health"

// Engine is the llama engine (engine.Llama).
type Engine struct{}

var _ engine.Splitter = Engine{}

func init() { engine.Register(Engine{}) }

// Name is engine.Llama.
func (Engine) Name() string { return engine.Llama }

// LaunchArgs is BuildArgs.
func (Engine) LaunchArgs(p core.Profile, pl core.Placement, port int, o engine.BuildOptions) ([]string, error) {
	return BuildArgs(p, pl, port, o)
}

// ChildEnv is ChildEnvOverrides.
func (Engine) ChildEnv(p core.Profile, pl core.Placement) []string { return ChildEnvOverrides(p, pl) }

// HealthPath is llama-server's /health.
func (Engine) HealthPath(core.Profile) string { return HealthPath }

// SlotCtxReader is ReadSlotCtx (/props) for every profile.
func (Engine) SlotCtxReader(core.Profile) func(ctx context.Context, addr, key string) (int, error) {
	return ReadSlotCtx
}

// NewLoadLog is a reader of llama.cpp's buffer-size and host-memory lines.
func (Engine) NewLoadLog() engine.LoadLog { return NewLoadLog() }

// SplitFractions is the --tensor-split weights over their sum.
func (Engine) SplitFractions(p core.Profile, pl core.Placement) []float64 {
	return SplitFractions(p, pl)
}

// WantHostDeviceLast is the package's WantHostDeviceLast.
func (Engine) WantHostDeviceLast(p core.Profile, settingFirst bool) bool {
	return WantHostDeviceLast(p, settingFirst)
}

// LocalDeviceLast is the package's LocalDeviceLast.
func (Engine) LocalDeviceLast(p core.Profile, pl core.Placement, o engine.BuildOptions) bool {
	return LocalDeviceLast(p, pl, o)
}

// DeviceOrder is the package's DeviceOrder.
func (Engine) DeviceOrder(p core.Profile, pl core.Placement, o engine.BuildOptions) []int {
	return DeviceOrder(p, pl, o)
}

// HostLaunchArgs is the package's HostLaunchArgs.
func (Engine) HostLaunchArgs(p core.Profile, o engine.HostOptions) []string {
	return HostLaunchArgs(p, o)
}

// ProjectArgs is the package's ProjectArgs.
func (Engine) ProjectArgs(p core.Profile, pl core.Placement, o engine.BuildOptions, bin string) ([]string, []string, error) {
	return ProjectArgs(p, pl, o, bin)
}

// ProjectArgsHosted is the package's ProjectArgsHosted.
func (Engine) ProjectArgsHosted(p core.Profile, pl core.Placement, host int, hostLast, noMmap bool, o engine.BuildOptions, bin string) ([]string, []string, []int, error) {
	return ProjectArgsHosted(p, pl, host, hostLast, noMmap, o, bin)
}
