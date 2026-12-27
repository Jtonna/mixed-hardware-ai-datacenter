package engine_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	_ "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/builtin"
)

func TestRegistryHasTheBuiltInEngines(t *testing.T) {
	if got := engine.Names(); !reflect.DeepEqual(got, []string{"generic", "llama"}) {
		t.Fatalf("Names() = %v", got)
	}
	for _, n := range []string{engine.Llama, engine.Generic} {
		e, ok := engine.Lookup(n)
		if !ok || e.Name() != n {
			t.Fatalf("Lookup(%q) = %v, %v", n, e, ok)
		}
	}
	if _, ok := engine.Lookup("vllm"); ok {
		t.Fatal("an unregistered engine was found")
	}
}

// Absent, the engine is the one the kind implies; the empty kind is llama,
// as the arg builders have always treated it.
func TestForByKindAndField(t *testing.T) {
	for _, tc := range []struct {
		p    core.Profile
		want string
	}{
		{core.Profile{Kind: core.KindLlama}, engine.Llama},
		{core.Profile{Kind: ""}, engine.Llama},
		{core.Profile{Kind: core.KindCommand}, engine.Generic},
		{core.Profile{Kind: core.KindLlama, Engine: engine.Llama}, engine.Llama},
		{core.Profile{Kind: core.KindCommand, Engine: engine.Generic}, engine.Generic},
	} {
		if got := engine.For(tc.p).Name(); got != tc.want {
			t.Errorf("For(%+v) = %s, want %s", tc.p, got, tc.want)
		}
	}
}

func TestForUnregisteredPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("For of an unregistered engine did not panic")
		}
	}()
	engine.For(core.Profile{Name: "x", Engine: "vllm"})
}

func TestRegisterTwicePanics(t *testing.T) {
	e, _ := engine.Lookup(engine.Llama)
	defer func() {
		if recover() == nil {
			t.Fatal("a second llama was registered")
		}
	}()
	engine.Register(e)
}

// Only llama splits; the helpers give a non-splitting engine one node's
// worth of everything (an even split, placement order, no projection).
func TestHelpersOfANonSplitter(t *testing.T) {
	g := engine.For(core.Profile{Kind: core.KindCommand})
	if _, ok := g.(engine.Splitter); ok {
		t.Fatal("generic must not be a Splitter")
	}
	if _, ok := engine.For(core.Profile{Kind: core.KindLlama}).(engine.Splitter); !ok {
		t.Fatal("llama must be a Splitter")
	}
	p := core.Profile{Kind: core.KindCommand}
	pl := core.Placement{Nodes: []core.PlacedNode{{ID: "a", Local: true}, {ID: "b"}}}
	if got := engine.SplitFractions(g, p, pl); !reflect.DeepEqual(got, []float64{0.5, 0.5}) {
		t.Errorf("SplitFractions = %v", got)
	}
	if got := engine.SplitFractions(g, p, core.Placement{}); got != nil {
		t.Errorf("SplitFractions of no nodes = %v", got)
	}
	if got := engine.DeviceOrder(g, p, pl, engine.BuildOptions{}); !reflect.DeepEqual(got, []int{0, 1}) {
		t.Errorf("DeviceOrder = %v", got)
	}
	if engine.LocalDeviceLast(g, p, pl, engine.BuildOptions{}) || engine.WantHostDeviceLast(g, p, false) {
		t.Error("a non-splitter never reorders")
	}
	if got := engine.HostLaunchArgs(g, p, engine.HostOptions{}); got != nil {
		t.Errorf("HostLaunchArgs = %v", got)
	}
	if _, _, err := engine.ProjectArgs(g, p, pl, engine.BuildOptions{}, "fit"); err != engine.ErrNoProjection {
		t.Errorf("ProjectArgs err = %v", err)
	}
	if _, _, _, err := engine.ProjectArgsHosted(g, p, pl, 0, true, false, engine.BuildOptions{}, "fit"); err != engine.ErrNoProjection {
		t.Errorf("ProjectArgsHosted err = %v", err)
	}
}

// The readiness and context rules the scheduler had in lifecycle.go and
// runner.go: llama polls /health and reads /props; a command profile polls
// its check_endpoint (else /health) and reads /props only when that is
// /health.
func TestHealthAndSlotCtxRules(t *testing.T) {
	l := engine.For(core.Profile{Kind: core.KindLlama, CheckEndpoint: "/ignored"})
	if got := l.HealthPath(core.Profile{Kind: core.KindLlama}); got != "/health" {
		t.Errorf("llama health = %q", got)
	}
	if l.SlotCtxReader(core.Profile{Kind: core.KindLlama}) == nil {
		t.Error("llama reads its context")
	}
	g := engine.For(core.Profile{Kind: core.KindCommand})
	for _, tc := range []struct {
		check, health string
		reads         bool
	}{
		{"", "/health", true},
		{"/health", "/health", true},
		{"/ready", "/ready", false},
		{"ready", "ready", false},
	} {
		p := core.Profile{Kind: core.KindCommand, CheckEndpoint: tc.check}
		if got := g.HealthPath(p); got != tc.health {
			t.Errorf("check %q: health %q, want %q", tc.check, got, tc.health)
		}
		if got := g.SlotCtxReader(p) != nil; got != tc.reads {
			t.Errorf("check %q: reads context %v, want %v", tc.check, got, tc.reads)
		}
	}
	var _ func(context.Context, string, string) (int, error) = l.SlotCtxReader(core.Profile{})
}

// Both engines read a child's load log as llama's reader does (kept as it
// was before the seam for kind: command).
func TestLoadLogOfBothEngines(t *testing.T) {
	for _, k := range []core.Kind{core.KindLlama, core.KindCommand} {
		ll := engine.For(core.Profile{Kind: k}).NewLoadLog()
		ll.Feed("load_tensors:        CUDA0 model buffer size =  1300.00 MiB")
		if s := ll.Snapshot(); len(s.Devices) != 1 || s.Devices[0].ModelMiB != 1300 {
			t.Errorf("kind %q: %+v", k, s)
		}
	}
}
