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
			"expect": []string{"past use is not known", "Not known", "Loads are listed here when the event history is on."},
			"absent": []string{"in the kept history", "loads in the event history", "Not loaded yet", "Not measured yet", "It has not been loaded", "No load in this time", "never"}}),
	}})
	// a loaded model's requests are counted by the server without the history
	m["state"], m["requests_served"] = "ready", 41
	m["instances"] = []any{map[string]any{"profile": "a", "state": "ready", "nodes": []any{"node-a"}, "requests_served": 41}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		page("models: its page, loaded, history off", map[string]any{"expect": []string{"Requests served41"}}),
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

// The unit labels: memory reads GiB and a file's size GB, on the Models list,
// its panel, the model's page and the Zones page, for one set of zones. A
// memory figure labelled GB, or the file size labelled GiB, fails.
//
// A file size is what a page says a model file's size is (fileSize(): the list,
// the panel, the page's header and "File size") and the disk line. Upload
// progress is not one: it counts bytes moved, in 2^30, and reads "x GiB of y
// GiB" or "y GiB to upload" beside the file's GB.
func TestUINextMemoryAndFileUnitLabels(t *testing.T) {
	var fleet []zn
	for i, name := range []string{"node-a", "node-b"} {
		fleet = append(fleet, zn{id: znMac(i + 1), name: name, group: "rack-a", state: "free", chip: "Oberon", usedGB: 0, totalGB: 13, temp: 55, addr: "192.0.2.11", uptime: 1})
	}
	// the file: 7.6e9 bytes, "7.6 GB" (in 2^30 it would be 7.1); the memory: 6.8 and 13.0
	m := map[string]any{"key": "a.gguf", "kind": "llama", "exists": true, "file": "a.gguf", "name": "A", "short_name": "a", "size_bytes": 7600000000,
		"state": "not_loaded", "profile_count": 1, "events": []any{}, "charts": map[string]any{"loads": []any{}},
		"fit":      map[string]any{"need_mib": 7000, "basis": "configured", "min_nodes": 1, "budgets_mib": []any{13312, 26624}, "cluster_budget_mib": 26624},
		"profiles": []any{map[string]any{"id": "a", "stage": "production", "shown_name": "a", "needs_mib": 7000, "needs_basis": "estimated", "parallel": 1}}}
	fetch := ovFetch(znNow, ovRequests(znNow), true)
	for k, v := range znFetch(fleet, true) {
		fetch[k] = v
	}
	fetch["/api/models"] = map[string]any{"version": 1, "models": []any{m}, "disk": map[string]any{"trash_count": 0, "models_writable": true}}
	fetch["/api/models/a.gguf"] = m
	st := znStatus(fleet)
	// any figure in GB or MB other than the file's size; the file's size in GiB,
	// upload progress aside
	wrong := []string{`(?<![0-9.,])(?!7\.6 ?GB)[0-9][0-9.,]* ?[GM]B(?!/s)`, `(?<![0-9.,])(?<!of )7\.[16] ?GiB(?! of | to upload)`}
	view := func(name, route string, expect ...string) map[string]any {
		return map[string]any{"name": name, "route": route, "status": st, "width": 1536, "expect": []string{}, "page": expect, "notOnPageRe": wrong}
	}
	uiExec(t, znSpec(fetch,
		view("units: the Models list", "#/models", "~6.8 GiB", "7.6 GB"),
		view("units: the panel", "#/models?model=a.gguf", "needs ~6.8 GiB", "7.6 GB"),
		view("units: the model's page", "#/models/a.gguf", "6.8 GiB", "13.0 GiB", "7.6 GB"),
		view("units: the Zones page", "#/zones", "Used / total", "0.0 / 13.0 GiB", "0 / 26 GiB"),
		view("units: the Overview's zones", "#/overview", "Used / total", "0.0 / 13.0 GiB"),
		view("units: a group's panel", "#/zones/group/rack-a", "of 26 GiB total"),
		view("units: a zone's panel", "#/zones?zone="+znMac(1), "of 13.0 GiB total")))
	// loaded: a zone's pair on the Models panel and page is what this model uses
	// of the usable memory, and says so
	m["state"] = "ready"
	m["instances"] = []any{map[string]any{"profile": "a", "state": "ready", "device_total_mib": 7000, "nodes": []any{map[string]any{"id": znMac(1), "role": "host", "share": 1, "budget_mib": 12800,
		"memory": []any{map[string]any{"device": "GPU0", "model_mib": 6000, "kv_mib": 700, "compute_mib": 300, "total_mib": 7000}}},
		map[string]any{"id": znMac(2), "role": "helper", "share": 0, "budget_mib": 12800}}}}
	st["instances"] = m["instances"]
	uiExec(t, znSpec(fetch,
		view("units: the panel, loaded", "#/models?model=a.gguf", "6.8 / 12.5 GiB usable"),
		view("units: the model's page, loaded", "#/models/a.gguf", "6.8 / 12.5 GiB usable", "– / 12.5 GiB usable", "against the usable memory of the empty cluster")))
	// a need not known: the chart's caption still says which memory. And an
	// Activity memory sample names its total
	m["fit"], m["state"], m["instances"] = nil, "not_loaded", []any{}
	st["instances"] = []any{}
	fetch["/api/history"] = map[string]any{"events": []any{map[string]any{"seq": 1, "ts": znNow.UnixMilli() - 60000, "type": "nodeMemory", "severity": "info", "nodes": []any{},
		"data": map[string]any{"available_mib": 6144, "total_mib": 13312}}}}
	uiExec(t, znSpec(fetch,
		view("units: the model's page, need not known", "#/models/a.gguf", "Against the usable memory of the empty cluster"),
		view("units: Activity, a memory sample", "#/activity", "6.0 GiB free of 13.0 GiB total")))
}
