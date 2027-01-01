package api

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The second file of a script profile has its use counted under the other
// file: its page does not say below that it has not been loaded. A model
// file's size is in one unit, decimal GB, in the list, the panel and its page.
// Where it runs is not known: its page says so in the panel's words, no dash.
func TestUINextModelSecondFilePageAndSizes(t *testing.T) {
	now := time.Now()
	entry := func(file string, size int) map[string]any {
		return map[string]any{"key": file, "kind": "llama", "exists": true, "file": file, "name": file, "short_name": file, "size_bytes": size,
			"state": "not_loaded", "profile_count": 1, "events": []any{}, "charts": map[string]any{"loads": []any{}},
			"profiles": []any{map[string]any{"id": "painter", "stage": "production", "shown_name": "painter", "needs_mib": 5120, "needs_basis": "estimated"}}}
	}
	big, second := entry("a-big.gguf", 9000000000), entry("b-second.gguf", 4900000000)
	fetch := ovFetch(now, ovRequests(now), true)
	fetch["/api/models"] = map[string]any{"version": 1, "models": []any{big, second}, "disk": map[string]any{"trash_count": 0, "models_writable": true}}
	fetch["/api/models/a-big.gguf"], fetch["/api/models/b-second.gguf"] = big, second
	fetch["/api/config"] = map[string]any{"revision": 3, "profiles": map[string]any{"painter": map[string]any{"kind": "script", "script": "x"}}}
	st := ovStatus(now)
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: the sizes in the list", "route": "#/models", "status": st, "width": 1536,
			"expect": []string{"9.0 GB", "4.9 GB"}},
		map[string]any{"name": "models: the size in the panel", "route": "#/models?model=b-second.gguf", "status": st, "width": 1536,
			"page": []string{"4.9 GB", "Runs on: Not known yet"}},
		map[string]any{"name": "models: the page of the second file", "route": "#/models/b-second.gguf", "status": st, "width": 1536,
			"text":   map[string]any{"div.stat span[data-words]": "Not known yet"},
			"expect": []string{"4.9 GB", "No load is listed here", "Its use is counted under a-big.gguf."},
			"absent": []string{"4.6 GB", "It has not been loaded", "Not loaded yet", "Not measured yet", "No load or refusal of this model"}},
		map[string]any{"name": "models: the page of the main file", "route": "#/models/a-big.gguf", "status": st, "width": 1536,
			"expect": []string{"9.0 GB", "It has not been loaded", "Not loaded yet", "Not measured yet"}, "absent": []string{"8.4 GB", "No load is listed here"}},
	}})
	// the comparison's heading counts the zones there are: one is "1 zone"
	for n, heading := range map[int]string{1: "On 1 zone", 2: "On 1 and 2 zones"} {
		few := ovStatus(now)
		view := few["view"].(map[string]any)
		view["nodes"] = view["nodes"].([]any)[:n]
		uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
			map[string]any{"name": "models: the page with few zones", "route": "#/models/a-big.gguf", "status": few, "width": 1536,
				"expect": []string{heading}, "absent": []string{"On 1 zones"}},
		}})
	}
	// with the event history off the second file still says where its use is counted
	second["history"] = false
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: the page of the second file, history off", "route": "#/models/b-second.gguf", "status": st, "width": 1536,
			"expect": []string{"Its use is counted under a-big.gguf."}, "absent": []string{"It has not been loaded"}},
	}})
}

// The page of a model whose own answer fails says so: the catalog entry fills
// the head, and the charts and the usage would otherwise wait without a word.
func TestUINextModelPageSaysWhatCouldNotBeRead(t *testing.T) {
	now := time.Now()
	fetch := ovFetch(now, ovRequests(now), true)
	fetch["/api/models"] = map[string]any{"version": 1, "disk": map[string]any{"trash_count": 0, "models_writable": true}, "models": []any{map[string]any{"key": "a.gguf", "kind": "llama", "exists": true,
		"file": "a.gguf", "name": "a.gguf", "short_name": "a.gguf", "size_bytes": 9000000000, "state": "not_loaded", "profile_count": 0, "profiles": []any{}}}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: the page without its own answer", "route": "#/models/a.gguf", "status": ovStatus(now), "width": 1536,
			"expect": []string{"9.0 GB", "The loads and the past use could not be read: "}},
	}})
}

// A script profile no model file is known for: its page says under "Runs on"
// what the panel says, no dash.
func TestUINextModelScriptProfileWithoutFileRunsOn(t *testing.T) {
	now := time.Now()
	m := map[string]any{"key": "command:pictures", "kind": "command", "exists": true, "name": "pictures", "file": "", "brand": "command", "state": "not_loaded",
		"profile_count": 1, "profiles": []any{map[string]any{"id": "pictures", "stage": "production", "shown_name": "pictures", "needs_mib": 7000, "needs_basis": "the script's plan"}}}
	fetch := ovFetch(now, ovRequests(now), true)
	fetch["/api/models"] = map[string]any{"version": 1, "models": []any{m}, "disk": map[string]any{"trash_count": 0, "models_writable": true}}
	fetch["/api/models/command:pictures"] = m
	fetch["/api/config"] = map[string]any{"revision": 3, "profiles": map[string]any{"pictures": map[string]any{"kind": "script", "script": "x"}}}
	st := ovStatus(now)
	const words = "Where its script places it"
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: the panel of a script profile without a file", "route": "#/models?model=command:pictures", "status": st, "width": 1536,
			"page": []string{words}},
		map[string]any{"name": "models: its page", "route": "#/models/command:pictures", "status": st, "width": 1536,
			"text": map[string]any{"div.stat span[data-words]": words},
			// no measured flag: the page decides like the panel, by the flags and not by the basis' words
			"expect": []string{"estimated"}, "absent": []string{"measured"}},
	}})
}

// A refused alias is marked as a refused text field is: the list of names is
// set invalid, and the stylesheet gives it the same border.
func TestUINextRefusedAliasIsMarked(t *testing.T) {
	get, base := fixtureStart(t, "--catalog", "--scripts")
	var cfg map[string]any
	get("/api/config", &cfg)
	cfg["profiles"].(map[string]any)["speech"] = map[string]any{"kind": "command", "cmd": "server --port ${PORT}", "needs_mib": 9100, "aliases": []any{"talk"}}
	refused := []any{`profile "speech": aliases: "talk" is already an alias of profile "other"`}
	answers := map[string]any{"/api/config": cfg, "/api/config/profiles/speech": map[string]any{"$status": 400, "$body": map[string]any{"error": map[string]any{
		"message": "the configuration is invalid", "type": "invalid_config", "messages": refused}}}}
	const marked = "section.prf-editor div.tags[aria-invalid=true]"
	uiExec(t, map[string]any{"shell": "next", "app": true, "base": base, "cases": []any{
		map[string]any{"name": "a refused alias", "route": "#/profiles/speech", "status": "fetch", "fetch": answers,
			"click":  []any{"button[data-save]", "div.dlg-foot button.pri"},
			"expect": []string{"is already an alias of profile"}, "pageHas": []string{marked}},
		map[string]any{"name": "removing the refused alias takes the mark off", "route": "#/profiles/speech", "status": "fetch", "fetch": answers,
			"click":  []any{"button[data-save]", "div.dlg-foot button.pri", "section.prf-editor div.tags button"},
			"absent": []string{"is already an alias of profile"}, "pageNone": []string{marked}},
	}})
	css, err := os.ReadFile("ui/next/app.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range strings.Split(string(css), "}") {
		if strings.Contains(rule, ".input[aria-invalid=true]") && strings.Contains(rule, ".tags[aria-invalid=true]") && strings.Contains(rule, "border-color:var(--failed)") {
			return
		}
	}
	t.Error("no rule gives a refused list of names (.tags) the border of a refused text field")
}
