package scheduler

import (
	"context"
	"sort"
)

// EngineUse is one use of an engine build the scheduler holds: an instance
// of a kind: script profile whose plan names it (loaded, starting or
// stopping), or a queued request's plan that names it. The engine store
// refuses to remove a build while it has a use (DELETE /api/engines/...).
type EngineUse struct {
	Engine, Build string
	Profile       string
	// What is "instance <state>" or "queued plan".
	What string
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
		if e == nil || e.script == nil || e.script.plan == nil {
			continue
		}
		for _, r := range e.script.plan.Roles {
			add(EngineUse{Engine: r.Engine, Build: r.Build, Profile: name, What: "queued plan"})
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
