package api

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Removing an engine's last build (DELETE /api/engines/{engine}/{build} when
// no other build of the engine is listed) takes the engine out of the store,
// so on top of the build's own uses (engineUses) it is refused while
// anything may still use the engine at all:
//
//   - an engine the registry knows (engine.Lookup, the check that decides
//     which engines a non-script profile may name, config/validate.go): a
//     profile can name it without a script, and the built-in kinds move
//     onto its package; before this route allowed the active build to go,
//     the active build rule kept it, and this rule keeps it the same;
//   - any profile, of any kind and stage (test profiles too), whose engines
//     field pins the engine to another build (a pin of this build is a use
//     of the build, which the scheduler names);
//   - any kind: script profile whose script names the engine with a
//     literal: load("@<engine>//...") or engine("<engine>", ...)
//     (script.EngineMentions, read from the syntax tree: comments and data
//     strings are not mentions). Not seen: a name the script computes, and
//     an engine a library of another engine names. Such a script is a use
//     while it runs (engineUses: "script running"); once the engine is gone
//     its next plan fails with "engine: no engine ..." or, for a load,
//     "no engine ...".
//
// Each reason names the profile and its stage and says what to change.
// lastBuildUses is that list for the configuration at hand.
func lastBuildUses(cfgProfiles map[string]*core.Profile, ref enginestore.Ref) []string {
	var out []string
	if _, ok := engine.Lookup(ref.Engine); ok {
		out = append(out, fmt.Sprintf("engine %s is a registered engine (profiles may name it without a script): its last build is not removed through the API", ref.Engine))
	}
	names := make([]string, 0, len(cfgProfiles))
	for name := range cfgProfiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := cfgProfiles[name]
		if p == nil {
			continue
		}
		stage, _ := config.EffectiveStage(p)
		who := fmt.Sprintf("profile %s (stage %s)", name, stage)
		if b, ok := p.Engines[ref.Engine]; ok {
			if b != ref.Build {
				out = append(out, fmt.Sprintf("%s: its engines field pins engine %s to build %s; remove %s from its engines field, or delete the profile", who, ref.Engine, b, ref.Engine))
			}
			continue
		}
		if p.Kind != core.KindScript {
			continue
		}
		ms, err := script.EngineMentions(p.Script)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: its script cannot be read (%v), so it may name engine %s; fix or delete the profile", who, err, ref.Engine))
			continue
		}
		var at []string
		for _, m := range ms {
			if m.Engine == ref.Engine {
				at = append(at, fmt.Sprintf("line %d: %s", m.Line, m.Call))
			}
		}
		if len(at) > 0 {
			out = append(out, fmt.Sprintf("%s: its script names engine %s at %s; change or remove those lines, or delete the profile", who, ref.Engine, strings.Join(at, ", ")))
		}
	}
	return out
}
