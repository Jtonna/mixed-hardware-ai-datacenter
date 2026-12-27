// Package generic is the engine of a kind: command profile: a fixed
// command line with ${PORT}, started on the scheduler's machine alone,
// ready when its check_endpoint answers. It does not split a model.
//
// Kept as it was before the engine seam (step 1a): a command child's output
// is read with llama's load-log reader and, when the profile has no
// check_endpoint other than /health, its context per slot is read from
// /props as for llama-server (a command profile often runs a llama-server
// of its own). Whether a generic engine should do either is for a later
// step.
package generic

import (
	"context"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
)

// defaultHealthPath is polled when a profile has no check_endpoint.
const defaultHealthPath = "/health"

// Engine is the generic engine (engine.Generic).
type Engine struct{}

var _ engine.Engine = Engine{}

func init() { engine.Register(Engine{}) }

// Name is engine.Generic.
func (Engine) Name() string { return engine.Generic }

// LaunchArgs expands ${PORT} in the profile's cmd and splits it
// (ExpandCommand). The placement and options are not used.
func (Engine) LaunchArgs(p core.Profile, _ core.Placement, port int, _ engine.BuildOptions) ([]string, error) {
	return ExpandCommand(p.Cmd, port)
}

// ChildEnv is none: a command child's environment is never touched.
func (Engine) ChildEnv(core.Profile, core.Placement) []string { return nil }

// HealthPath is the profile's check_endpoint, else /health.
func (Engine) HealthPath(p core.Profile) string {
	if p.CheckEndpoint != "" {
		return p.CheckEndpoint
	}
	return defaultHealthPath
}

// SlotCtxReader is llama's /props reader when the health path is /health
// (no check_endpoint, or check_endpoint /health), else nil.
func (e Engine) SlotCtxReader(p core.Profile) func(ctx context.Context, addr, key string) (int, error) {
	if e.HealthPath(p) != defaultHealthPath {
		return nil
	}
	return llama.ReadSlotCtx
}

// NewLoadLog is llama's load-log reader (see the package comment).
func (Engine) NewLoadLog() engine.LoadLog { return llama.NewLoadLog() }
