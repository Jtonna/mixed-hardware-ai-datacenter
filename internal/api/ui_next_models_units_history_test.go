package api

import (
	"os"
	"strings"
	"testing"
	"time"
)

// A model's memory need reads the same in the list, the panel and its page, in
// the unit of the zones it is set beside. With the event history off
// its page says no past use is known: a dash, not 0, and no header speaks of
// the kept history.
func TestUINextModelNeedUnitAndHistoryOff(t *testing.T) {
	now := time.Now()
	m := map[string]any{"key": "a.gguf", "kind": "llama", "exists": true, "file": "a.gguf", "name": "A", "short_name": "a", "size_bytes": 7600000000,
		"state": "not_loaded", "profile_count": 1, "events": []any{}, "charts": map[string]any{"loads": []any{}},
		"fit":      map[string]any{"need_mib": 7000, "basis": "configured", "min_nodes": 1, "budgets_mib": []any{13312}, "cluster_budget_mib": 13312},
		"profiles": []any{map[string]any{"id": "a", "stage": "production", "shown_name": "a", "needs_mib": 7000, "needs_basis": "estimated", "parallel": 1}}}
	fetch := ovFetch(now, ovRequests(now), true)
	fetch["/api/models"] = map[string]any{"version": 1, "models": []any{m}, "disk": map[string]any{"trash_count": 0, "models_writable": true}}
	fetch["/api/models/a.gguf"] = m
	st := ovStatus(now)
	page := func(name string, more map[string]any) map[string]any {
		c := map[string]any{"name": name, "route": "#/models/a.gguf", "status": st, "width": 1536}
		for k, v := range more {
			c[k] = v
		}
		return c
	}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: the need in the list", "route": "#/models", "status": st, "width": 1536,
			"text": map[string]any{"div.mr[data-model=a.gguf] span.mdl-needs": "~6.8 GiB"}},
		map[string]any{"name": "models: the need in the panel", "route": "#/models?model=a.gguf", "status": st, "width": 1536,
			"page": []string{"needs ~6.8 GiB"}, "notOnPage": []string{"7.3 GiB"}},
		// the chart's need and what the zones give are in the same unit
		page("models: the need on its page", map[string]any{"expect": []string{"6.8 GiB", "13.0 GiB", "7.6 GB", "in the kept history"}, "absent": []string{"7.3 GB", "14.0 GB", "7.1 GiB"},
			"pageHas": []string{"div.cmp-wrap div.cmp-grid"}}),
	}})
	m["history"] = false
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		page("models: its page, history off", map[string]any{"text": map[string]any{"span[data-past]": "–"},
			"expect": []string{"past use is not known", "Loads are listed here when the event history is on."},
			"absent": []string{"in the kept history", "loads in the event history", "Not loaded yet", "never"}}),
	}})
	css, err := os.ReadFile("ui/next/app.css")
	if err != nil {
		t.Fatal(err)
	}
	// four comparison blocks: one row or two and two, never as many as happen to fit
	for _, want := range []string{".cmp-wrap{container-type:inline-size}", ".cmp-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr))",
		"@container (min-width:1090px){.cmp-grid{grid-template-columns:repeat(4,minmax(0,1fr))}}"} {
		if !strings.Contains(string(css), want) {
			t.Errorf("app.css lacks %q", want)
		}
	}
}

// The first field a form refuses takes the focus, a list of names too: its box
// takes none itself and passes it to its input.
func TestUINextRefusedListTakesFocus(t *testing.T) {
	get, base := fixtureStart(t, "--catalog", "--scripts")
	var cfg, schema map[string]any
	get("/api/config", &cfg)
	get("/api/config/schema", &schema)
	cfg["profiles"].(map[string]any)["speech"] = map[string]any{"kind": "command", "cmd": "server --port ${PORT}", "needs_mib": 9100}
	// no list of the form is required today, so the served schema is made to require one
	required := 0
	var require func(v any)
	require = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["key"] == "aliases" {
				x["required"] = true
				required++
			}
			for _, y := range x {
				require(y)
			}
		case []any:
			for _, y := range x {
				require(y)
			}
		}
	}
	require(schema)
	if required == 0 {
		t.Fatal("the schema has no field aliases")
	}
	uiExec(t, map[string]any{"shell": "next", "app": true, "base": base, "cases": []any{
		map[string]any{"name": "the first invalid field is a list", "route": "#/profiles/speech", "status": "fetch",
			"fetch": map[string]any{"/api/config": cfg, "/api/config/schema": schema},
			"click": []any{"button[data-save]"}, "focused": "section.prf-editor div.tags input"},
	}})
}
