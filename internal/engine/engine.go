// Package engine is the seam between Potluck's scheduler and the inference
// engines it starts. A profile names its engine (core.Profile.Engine, or by
// default the one its kind implies: llama for kind: llama, generic for kind:
// command); the scheduler asks the engine, through this package's
// registry, for everything that depends on the program being run: its
// command line, its environment, its readiness path, how to read its load
// log and its context.
//
// An engine that splits one model across several nodes (llama.cpp with RPC
// workers) also implements Splitter: the tensor split, the device order, a
// host launch on a node and the memory projection. The scheduler's placement
// logic is not part of any engine.
//
// The built-in engines are in internal/engine/llama and
// internal/engine/generic; internal/engine/builtin registers both.
package engine

import (
	"context"
	"errors"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Engine is one inference engine: what the scheduler needs to start a model
// server of a profile on the scheduler's machine and to watch it load.
type Engine interface {
	// Name is the engine's name in a profile's engine field.
	Name() string
	// LaunchArgs is the argv (argv[0] is the program) of p placed on pl,
	// listening on port, started by the scheduler on its own machine.
	LaunchArgs(p core.Profile, pl core.Placement, port int, o BuildOptions) ([]string, error)
	// ChildEnv is the extra environment of such a child, and of a
	// projection run (KEY=VALUE, set after the inherited environment).
	ChildEnv(p core.Profile, pl core.Placement) []string
	// HealthPath is the path polled until the child is ready.
	HealthPath(p core.Profile) string
	// SlotCtxReader reads, once the child of p is ready, the context per
	// slot it runs with; nil when the engine has no such reading for p.
	SlotCtxReader(p core.Profile) func(ctx context.Context, addr, key string) (int, error)
	// NewLoadLog returns a reader of a child's output lines that reports
	// the memory it loaded so far.
	NewLoadLog() LoadLog
}

// Splitter is an engine that splits one model across several nodes.
type Splitter interface {
	Engine
	// SplitFractions is every placement node's share of the model, in
	// placement order; nil for no nodes.
	SplitFractions(p core.Profile, pl core.Placement) []float64
	// WantHostDeviceLast reports whether a split load of p names its host's
	// own device last, settingFirst being the cluster setting
	// host_device_first.
	WantHostDeviceLast(p core.Profile, settingFirst bool) bool
	// LocalDeviceLast reports whether the command line of p on pl names the
	// local device last.
	LocalDeviceLast(p core.Profile, pl core.Placement, o BuildOptions) bool
	// DeviceOrder is, for each device position of the command line of p on
	// pl, the placement node it names.
	DeviceOrder(p core.Profile, pl core.Placement, o BuildOptions) []int
	// HostLaunchArgs is the engine's own part of a host launch of p on a
	// node (the agent adds the placement part).
	HostLaunchArgs(p core.Profile, o HostOptions) []string
	// ProjectArgs is the argv of a memory projection of p on pl run by the
	// program bin, and the device list it reports in.
	ProjectArgs(p core.Profile, pl core.Placement, o BuildOptions, bin string) (argv, devices []string, err error)
	// ProjectArgsHosted is ProjectArgs for p hosted on placement node host;
	// order maps line i of the output to placement node order[i].
	ProjectArgsHosted(p core.Profile, pl core.Placement, host int, hostLast, noMmap bool, o BuildOptions, bin string) (argv, devices []string, order []int, err error)
}

// ErrNoProjection is the projection error of an engine that is not a
// Splitter (the text is the one the scheduler has always logged).
var ErrNoProjection = errors.New("instance: only a kind: llama profile has a projection")

// SplitFractions is e's split of p on pl when e is a Splitter, else an even
// split (nil for no nodes).
func SplitFractions(e Engine, p core.Profile, pl core.Placement) []float64 {
	if s, ok := e.(Splitter); ok {
		return s.SplitFractions(p, pl)
	}
	n := len(pl.Nodes)
	if n == 0 {
		return nil
	}
	out := make([]float64, n)
	for i := range out {
		out[i] = 1 / float64(n)
	}
	return out
}

// LocalDeviceLast is e's LocalDeviceLast when e is a Splitter, else false.
func LocalDeviceLast(e Engine, p core.Profile, pl core.Placement, o BuildOptions) bool {
	s, ok := e.(Splitter)
	return ok && s.LocalDeviceLast(p, pl, o)
}

// WantHostDeviceLast is e's WantHostDeviceLast when e is a Splitter, else
// false.
func WantHostDeviceLast(e Engine, p core.Profile, settingFirst bool) bool {
	s, ok := e.(Splitter)
	return ok && s.WantHostDeviceLast(p, settingFirst)
}

// DeviceOrder is e's DeviceOrder when e is a Splitter, else placement order.
func DeviceOrder(e Engine, p core.Profile, pl core.Placement, o BuildOptions) []int {
	if s, ok := e.(Splitter); ok {
		return s.DeviceOrder(p, pl, o)
	}
	order := make([]int, len(pl.Nodes))
	for i := range order {
		order[i] = i
	}
	return order
}

// ProjectArgs is e's ProjectArgs when e is a Splitter, else ErrNoProjection.
func ProjectArgs(e Engine, p core.Profile, pl core.Placement, o BuildOptions, bin string) (argv, devices []string, err error) {
	if s, ok := e.(Splitter); ok {
		return s.ProjectArgs(p, pl, o, bin)
	}
	return nil, nil, ErrNoProjection
}

// ProjectArgsHosted is e's ProjectArgsHosted when e is a Splitter, else
// ErrNoProjection.
func ProjectArgsHosted(e Engine, p core.Profile, pl core.Placement, host int, hostLast, noMmap bool, o BuildOptions, bin string) (argv, devices []string, order []int, err error) {
	if s, ok := e.(Splitter); ok {
		return s.ProjectArgsHosted(p, pl, host, hostLast, noMmap, o, bin)
	}
	return nil, nil, nil, ErrNoProjection
}

// HostLaunchArgs is e's HostLaunchArgs when e is a Splitter, else nil.
func HostLaunchArgs(e Engine, p core.Profile, o HostOptions) []string {
	if s, ok := e.(Splitter); ok {
		return s.HostLaunchArgs(p, o)
	}
	return nil
}
