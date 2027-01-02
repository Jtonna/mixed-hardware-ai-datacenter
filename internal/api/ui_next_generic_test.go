package api

import (
	"fmt"
	"testing"
)

// Potluck is generic: the pages count machines as zones whatever their host
// names are (build-92, B3). A cluster whose every host name starts with ps5
// used to read "1 PS5"; it reads "1 zone" now, like any other cluster.
func TestUINextZonesCountWordIgnoresHostNames(t *testing.T) {
	fetch := fixtureAnswers(t, []string{"--models", "five"}, "/api/models", "/api/status")
	st := mcpCopy(t, fetch["/api/status"])
	view, _ := st["view"].(map[string]any)
	nodes, _ := view["nodes"].([]any)
	if len(nodes) == 0 {
		t.Fatal("the fixture's status has no view.nodes")
	}
	for i, n := range nodes {
		if m, ok := n.(map[string]any); ok {
			m["hostname"] = fmt.Sprintf("ps5-%02d", i+1)
		}
	}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: every host named ps5-*, still zones", "route": "#/models/" + mdlOlder, "status": st,
			"expect": []string{"would load on 1 zone"}, "has": []string{"span[data-would='1']"},
			"notOnPageRe": []string{`\b1 PS5\b`, `PS5s`}},
	}})
}

// The memory floor's risk speaks of a shared-memory machine, not a console
// (build-92, B7), and no group of Settings names a product.
func TestUINextSettingsGenericWords(t *testing.T) {
	fetch := fixtureAnswers(t, []string{"--config", "normal"}, settingsPaths...)
	// bench_not_startable lists the names of the groups and benchmarks
	fetch["/api/bench/groups"] = map[string]any{"groups": []any{}}
	fetch["/api/bench/benchmarks"] = map[string]any{"benchmarks": []any{}}
	row := func(key string) string { return "div.setp-row[data-key=" + key + "]" }
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "settings: the memory floor's risk", "route": "#/settings/safety", "click": []string{row("load_memory_floor_mib") + " button.setp-more"},
			"page":      []string{"a load that is eating a shared-memory machine is no longer stopped in time, and the machine can crash."},
			"brandFree": true},
		map[string]any{"name": "settings: every group brand free", "route": "#/settings?q=e", "brandFree": true},
	}})
}
