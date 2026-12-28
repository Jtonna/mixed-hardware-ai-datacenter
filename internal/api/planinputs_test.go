package api

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
)

// GET /api/debug/plan-inputs answers the documented fields and nothing
// else: no address, no key, nothing /api/status does not name.
func TestPlanInputsRoute(t *testing.T) {
	e, _, _ := cfgEnv(t)
	if resp := e.post("/api/plan", `{"model":"alpha"}`); resp.StatusCode != 200 {
		t.Fatalf("plan: %d %s", resp.StatusCode, body(t, resp))
	}
	resp := e.get("/api/debug/plan-inputs")
	b := body(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(b), &doc); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(doc)); !slices.Equal(got, []string{"needs", "nodes", "placement_tolerance_mib", "truncated"}) {
		t.Errorf("top-level keys %v", got)
	}
	nodes, _ := doc["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("nodes %v", doc["nodes"])
	}
	n := nodes[0].(map[string]any)
	want := []string{"free", "headroom_mib", "held_mib", "hostname", "id", "last_file", "link_mbs", "live_budget_mib", "plan_budget_mib", "settle_ms", "shared_memory"}
	if got := slices.Sorted(maps.Keys(n)); !slices.Equal(got, want) {
		t.Errorf("node keys %v, want %v", got, want)
	}
	if n["id"] != "host-1" || n["headroom_mib"].(float64) != 256 {
		t.Errorf("node %v", n)
	}
	needs, _ := doc["needs"].([]any)
	if len(needs) != 1 || needs[0].(map[string]any)["profile"] != "alpha" {
		t.Errorf("needs %v, want alpha (sized by the plan check)", doc["needs"])
	}
	for _, bad := range []string{"addr", "token", "key", "secret"} {
		if strings.Contains(strings.ToLower(b), `"`+bad) {
			t.Errorf("answer has a %q field: %s", bad, b)
		}
	}
}
