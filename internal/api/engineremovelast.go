package api

import (
	"fmt"
	"regexp"
	"sort"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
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
//     field names the engine with another build (a pin of this build is a
//     use of the build, which the scheduler names);
//   - any kind: script profile whose script names the engine: an unpinned
//     load("@<engine>//...") or engine("<engine>") resolves the engine's
//     active build, so the profile would lose it. The script is read as
//     text: the engine's name as a quoted string, or after "@" in a load.
//     A name the script computes is not seen here; such a script is a use
//     while it runs (engineUses: "script running"), and once the engine is
//     gone its next load fails with "no engine".
//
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
	mention := scriptNamesEngine(ref.Engine)
	for _, name := range names {
		p := cfgProfiles[name]
		if p == nil {
			continue
		}
		// a pin of this very build is a use of the build already (the
		// scheduler's EngineUses: "pinned by its engines field")
		if b, ok := p.Engines[ref.Engine]; ok {
			if b != ref.Build {
				out = append(out, fmt.Sprintf("profile %s (its engines field names engine %s, build %s)", name, ref.Engine, b))
			}
			continue
		}
		if p.Kind == core.KindScript && mention.MatchString(p.Script) {
			out = append(out, fmt.Sprintf("profile %s (its script names engine %s, which reads the engine's active build)", name, ref.Engine))
		}
	}
	return out
}

// scriptNamesEngine matches a script text that names the engine: "name",
// 'name' or @name followed by "/" or ":".
func scriptNamesEngine(name string) *regexp.Regexp {
	q := regexp.QuoteMeta(name)
	return regexp.MustCompile(`["']` + q + `["']|@` + q + `[/:]`)
}
