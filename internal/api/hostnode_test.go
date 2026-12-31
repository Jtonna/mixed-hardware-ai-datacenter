package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// GET /api/profiles shows the node a profile serves from (by name).
func TestProfilesHostEntry(t *testing.T) {
	e := map[string]any{}
	hostEntry(e, scheduler.PlanReport{Host: core.HostNode, HostNode: "id-a"},
		map[string]string{"id-a": "console-a"})
	if e["host"] != "node" || e["host_node"] != "console-a" {
		t.Fatalf("%v", e)
	}
	e = map[string]any{}
	hostEntry(e, scheduler.PlanReport{Host: core.HostServer}, nil)
	if e["host"] != "server" || len(e) != 1 {
		t.Fatalf("%v", e)
	}
}

// The description goes through /api/config (as written) and /api/profiles.
func TestProfileDescriptionInTheAPI(t *testing.T) {
	e, _, _ := cfgEnv(t)
	if st, m := e.cdo("POST", "/api/config/profiles", cmdProfile("d1", 100, `"description":"for people"`), nil); st >= 300 {
		t.Fatalf("%d %v", st, m)
	}
	if b := body(t, e.get("/api/config")); !strings.Contains(b, `"description":"for people"`) {
		t.Fatalf("config: %s", b)
	}
	var doc map[string]any
	json.Unmarshal([]byte(body(t, e.get("/api/profiles"))), &doc)
	for _, p := range doc["profiles"].([]any) {
		if m := p.(map[string]any); m["id"] == "d1" && m["description"] != "for people" {
			t.Fatalf("%v", m)
		}
	}
	if st, _ := e.cdo("POST", "/api/config/profiles", cmdProfile("d2", 100, `"description":"a\nb"`), nil); st != 400 && st != 422 {
		t.Fatalf("a two-line description: %d", st)
	}
}
