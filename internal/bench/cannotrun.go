package bench

import (
	"fmt"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
)

// CannotRun is why this version cannot run a benchmark an older one could,
// or "". Its definition and the results of its past runs stay readable.
func CannotRun(b *benchspec.Benchmark) string {
	if b.Applied != nil || b.IsRecipe() {
		return fmt.Sprintf("%s is a recipe, which made its own profile from a model file; this version does not make profiles", b.Title())
	}
	for _, p := range b.Expand() {
		if p.Type == benchspec.PhaseContextFill {
			return fmt.Sprintf("%s has a %s phase, which needs the context size of the profile's plan; a profile this version runs has none", b.Title(), p.Type)
		}
	}
	return ""
}
