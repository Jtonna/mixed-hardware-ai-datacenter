package api

import (
	"testing"
	"time"
)

// The Models page with script profiles: a file's profiles count the script
// profile that uses the file and its panel and page mark it "Script profile";
// a script profile no file is known for reads "A script profile", never "A
// program on this machine", which stays the word for a command profile.
func TestUINextModelsScriptProfiles(t *testing.T) {
	now := time.Now()
	fetch := ovFetch(now, ovRequests(now), true)
	start := map[string]any{"action": "start", "would_start": true, "nodes": []any{"zone-01"}, "reason": ""}
	prof := func(id, stage string, ctx, need int) map[string]any {
		return map[string]any{"id": id, "stage": stage, "ctx": ctx, "parallel": 1, "needs_mib": need, "needs_basis": "estimated", "plan": start, "placement": "automatic"}
	}
	file := map[string]any{"key": "alpha-4b.gguf", "kind": "llama", "exists": true, "file": "alpha-4b.gguf", "name": "Alpha 4B", "short_name": "alpha-4b", "size_bytes": 4200000000,
		"state": "not_loaded", "profile_count": 2, "profiles": []any{prof("alpha", "production", 0, 5000), prof("alpha--copy", "test", 8192, 5200)},
		"fit": map[string]any{"need_mib": 5000, "basis": "estimated", "min_nodes": 1}}
	own := func(id string) map[string]any {
		return map[string]any{"key": "command:" + id, "kind": "command", "exists": true, "name": id, "file": "", "brand": "command", "state": "not_loaded", "profile_count": 1,
			"profiles": []any{prof(id, "production", 0, 7000)}}
	}
	fetch["/api/models"] = map[string]any{"version": 1, "models": []any{file, own("pictures"), own("speech")}, "disk": map[string]any{"trash_count": 0, "models_writable": true}}
	fetch["/api/models/alpha-4b.gguf"] = file
	fetch["/api/models/command:pictures"] = own("pictures")
	fetch["/api/config"] = map[string]any{"revision": 3, "profiles": map[string]any{
		"alpha": map[string]any{"kind": "script", "script": "x"}, "alpha--copy": map[string]any{"model": "alpha-4b.gguf"},
		"pictures": map[string]any{"kind": "script", "script": "x"}, "speech": map[string]any{"kind": "command", "cmd": "x"}}}
	st := ovStatus(now)
	const row = "div.mr[data-model='command:"
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: the list with script profiles", "route": "#/models", "status": st, "width": 1536,
			"text": map[string]any{"div.mr[data-model=alpha-4b.gguf] span.mdl-pc": "1 profile",
				row + "pictures'] span.mdl-sub": "A script profile", row + "speech'] span.mdl-sub": "A program on this machine"},
			"fetchedCount": map[string]int{`^GET /api/config( |$)`: 1}},
		map[string]any{"name": "models: the panel of a file marks its script profile", "route": "#/models?model=alpha-4b.gguf", "status": st, "width": 1536,
			"page": []string{"1 profile", "alpha", "Script profile", "and 1 test profile"}, "pageCount": map[string]int{"aside.side [data-kind=script]": 1},
			"pageHas": []string{"aside.side tr[data-profile=alpha] [data-kind=script]"}},
		map[string]any{"name": "models: the panel of a script profile without a file", "route": "#/models?model=command:pictures", "status": st, "width": 1536,
			"page": []string{"A script profile", "Where its script places it", "Script profile"}, "titles": []string{"No model file is known for this script profile"}},
		map[string]any{"name": "models: the panel of a command profile", "route": "#/models?model=command:speech", "status": st, "width": 1536,
			"page": []string{"A program on this machine", "This machine"}, "pageNone": []string{"aside.side [data-kind=script]"},
			"titles": []string{"A command profile has no model file to delete."}},
		map[string]any{"name": "models: a file's own page", "route": "#/models/alpha-4b.gguf", "status": st, "width": 1536,
			"expect": []string{"Script profile", "By its script", "alpha--copy"}, "count": map[string]int{"[data-kind=script]": 1}},
		map[string]any{"name": "models: the page of a script profile without a file", "route": "#/models/command:pictures", "status": st, "width": 1536,
			"expect": []string{"A script profile", "By its script"}, "absent": []string{"A program on this machine", "This machine"}},
	}})
	// the configuration cannot be read: the page stands, with the words it had
	delete(fetch, "/api/config")
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "models: kinds not known", "route": "#/models?model=alpha-4b.gguf", "status": st, "width": 1536,
			"page": []string{"1 profile", "alpha"}, "pageNone": []string{"[data-kind=script]"}, "fetchedCount": map[string]int{`^GET /api/config( |$)`: 1}},
	}})
}
