package scheduler

import (
	"context"
	"sort"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// EngineUse is one use of an engine build the scheduler holds: an instance
// of a kind: script profile whose plan names it (loaded, starting or
// stopping), a queued request's plan that names it, or a kind: script
// profile whose engines field pins it. The engine store
// refuses to remove a build while it has a use (DELETE /api/engines/...).
type EngineUse struct {
	Engine, Build string
	Profile       string
	// What is "instance <state>", "queued plan", "script running" or
	// "pinned by its engines field".
	What string
	// Unknown: a profile script is running and has not said what it plans
	// yet; it may have resolved any build already (engine()), so it counts
	// as a use of every build (Engine and Build are empty).
	Unknown bool
}

// EngineUses lists every use of an engine build now, sorted.
func (s *Scheduler) EngineUses(ctx context.Context) ([]EngineUse, error) {
	return askRead(s, ctx, "engine uses", func(c *schedCore) []EngineUse { return c.engineUses() })
}

func (c *schedCore) engineUses() []EngineUse {
	var out []EngineUse
	seen := map[EngineUse]bool{}
	add := func(u EngineUse) {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	for name, in := range c.insts {
		if in == nil || in.script == nil {
			continue
		}
		for _, r := range in.script.plan.Roles {
			add(EngineUse{Engine: r.Engine, Build: r.Build, Profile: name, What: "instance " + in.state.String()})
		}
	}
	for name, e := range c.entries {
		if e == nil || e.script == nil {
			continue
		}
		if e.script.running {
			add(EngineUse{Profile: name, What: "script running", Unknown: true})
		}
		if e.script.plan == nil {
			continue
		}
		for _, r := range e.script.plan.Roles {
			add(EngineUse{Engine: r.Engine, Build: r.Build, Profile: name, What: "queued plan"})
		}
	}
	// A profile's engines pin is a use for as long as the profile says so,
	// whether or not it is loaded: read from the configuration, without
	// running its script.
	for name, p := range c.cfg.Profiles {
		if p == nil || p.Kind != core.KindScript {
			continue
		}
		for eng, build := range p.Engines {
			add(EngineUse{Engine: eng, Build: build, Profile: name, What: "pinned by its engines field"})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Engine != b.Engine {
			return a.Engine < b.Engine
		}
		if a.Build != b.Build {
			return a.Build < b.Build
		}
		if a.Profile != b.Profile {
			return a.Profile < b.Profile
		}
		return a.What < b.What
	})
	return out
}
