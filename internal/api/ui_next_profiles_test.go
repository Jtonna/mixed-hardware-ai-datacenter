package api

import "testing"

// The Profiles page (phase 5, no mockup): one row per profile (name and
// description, the model's short name, context, zones, the plan's pill),
// no placement lists in the table; the test profiles (profiles plan,
// section 9) hidden until "Show test profiles too (N)"; a pager; the search, filter, page and open
// profile in the address; the placements in the side panel with Edit,
// Duplicate and Delete; the editor and its save through the review dialog
// (dry run, a comment, then the write).
func TestUINextProfiles(t *testing.T) {
	fetch := fixtureAnswers(t, []string{"--catalog"}, "/api/profiles", "/api/models", "/api/config", "/api/config/schema", "/api/status")
	st := fetch["/api/status"]
	withProgram(fetch)
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "profiles: the list, test profiles hidden", "route": "#/profiles", "status": st,
			"expect": []string{"Profiles", "production", "test", "gemma-4-27b-long", "qwen3-32b-split", "Show test profiles too", "302", "10 profiles",
				"Would make room", "Cannot be placed", "Would wait", "gemma-4-12b"},
			"has":    []string{"tr[data-profile=gemma-4-27b-long]", "button[data-gen][aria-pressed=false]"},
			"absent": []string{"bench-gemma-4-12b-c16k-n1", "1–16 of"}},
		// no placement lists in the table: a plan's zones are only counted, in the panel
		map[string]any{"name": "profiles: no placements in the table", "route": "#/profiles?q=qwen3-32b-split", "status": st,
			"expect": []string{"qwen3-32b-split"}, "absent": []string{"pod-01", "pod-02", "pod-03"}},
		map[string]any{"name": "profiles: test profiles shown, with a pager", "route": "#/profiles?show=all", "status": st,
			"expect": []string{"bench-gemma-4-12b-c16k-n1", "Hide test profiles", "312 profiles", "1–16 of 312"}, "has": []string{"button[data-gen][aria-pressed=true]"}},
		map[string]any{"name": "profiles: page 2 from the address", "route": "#/profiles?show=all&page=2", "status": st, "expect": []string{"17–32 of 312"}},
		map[string]any{"name": "profiles: search counts the hidden ones", "route": "#/profiles?q=glm", "status": st,
			"expect": []string{"glm-4.5-air", "test match too"}, "absent": []string{"gemma-4-27b-long"}},
		map[string]any{"name": "profiles: nothing matches", "route": "#/profiles?q=zzzz", "status": st, "expect": []string{"No profile matches"}},
		map[string]any{"name": "profiles: a row opens the panel", "route": "#/profiles", "status": st, "click": []string{"tr[data-profile=qwen3-32b-split]"},
			"hash": "#/profiles?profile=qwen3-32b-split"},
		map[string]any{"name": "profiles: the panel holds the placements", "route": "#/profiles?profile=qwen3-32b-split", "status": st,
			"page":    []string{"Placement", "Its script says which zones it uses, at each load.", "Where it would go now", "Open in Placement preview", "Edit", "Duplicate", "Delete"},
			"pageHas": []string{"aside.side a[data-act=edit]"},
			"has":     []string{"tr.sel[data-profile=qwen3-32b-split]"}},
		map[string]any{"name": "profiles: the editor", "route": "#/profiles/img-cmd", "status": st,
			"expect": []string{"Edit profile", "img-cmd", "Command", "Memory need", "Back to the list", "Save"}, "absent": []string{"Context size", "Forced zones"}, "none": []string{"tr[data-profile=img-cmd]"}},
		// the kind has no default: none is chosen, and a save asks for one
		map[string]any{"name": "profiles: a new one has no kind", "route": "#/profiles/new", "status": st, "click": []string{"button[data-save]"},
			"has":  []string{`select[id^=f-kind-] option[value=""][selected]`, "select[id^=f-kind-] option[value=script]", "select[id^=f-kind-] option[value=command]"},
			"none": []string{"select[id^=f-kind-] option[value=llama]", "div.dlg"}, "expect": []string{"Choose a kind", "This is required."}, "absent": []string{"Context size", "Readiness path"}},
		map[string]any{"name": "profiles: a copy", "route": "#/profiles/new?from=img-cmd", "status": st, "expect": []string{"New profile, copied from", "Name"}},
		map[string]any{"name": "profiles: a profile that does not exist", "route": "#/profiles/nope", "status": st, "expect": []string{"There is no profile nope"}},
	}})

	// stored profiles of a kind this version does not run are counted apart
	kept := map[string]any{}
	for k, v := range fetch {
		kept[k] = v
	}
	kept["/api/profiles"] = map[string]any{"profiles": []any{
		map[string]any{"id": "prod-a", "kind": "script", "stage": "production", "model": "a.gguf"},
		map[string]any{"id": "trial-a", "kind": "script", "stage": "test", "stage_set": true, "model": "a.gguf"},
		map[string]any{"id": "old-a", "kind": "old", "stage": "test", "stage_set": true, "model": "a.gguf"},
		map[string]any{"id": "old-b", "kind": "old", "stage": "test", "stage_set": true, "model": "a.gguf"},
	}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": kept, "cases": []any{
		map[string]any{"name": "profiles: stored ones apart", "route": "#/profiles", "status": st,
			"expect": []string{"1 production · 1 test · 2 stored, not run", "Show test and stored profiles too", "1 test · 2 stored", "1 profile"},
			"has":    []string{"tr[data-profile=prod-a]", "[data-kept-count='2']"}, "none": []string{"tr[data-profile=old-a]", "tr[data-profile=trial-a]"}},
		map[string]any{"name": "profiles: stored ones shown", "route": "#/profiles?show=all", "status": st,
			"expect": []string{"Hide test and stored profiles", "4 profiles"}, "has": []string{"tr[data-profile=old-a]", "tr[data-profile=trial-a]"}},
		map[string]any{"name": "profiles: the search counts stored ones", "route": "#/profiles?q=old", "status": st,
			"expect": []string{"2 stored profiles match. Show the test and stored profiles too to see them."}},
		map[string]any{"name": "profiles: the search finds one stored", "route": "#/profiles?q=old-b", "status": st,
			"expect": []string{"1 stored profile matches. Show the test and stored profiles too to see it."}},
	}})

	// deleting a script profile shows its script as it reads, not as JSON
	del := map[string]any{}
	for k, v := range fetch {
		del[k] = v
	}
	del["GET /api/config/profiles/qwen3-32b-split"] = map[string]any{"revision": 412, "profile": map[string]any{"kind": "script"}}
	del["DELETE /api/config/profiles/qwen3-32b-split"] = map[string]any{"changed": true, "revision": 412, "diff": []any{map[string]any{"path": "profiles.qwen3-32b-split",
		"old": map[string]any{"kind": "script", "options": map[string]any{"nodes": []any{"node-a"}}, "script": "def plan(ctx):\n    return \"x\"\n"}}}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": del, "cases": []any{
		map[string]any{"name": "profiles: the delete dialog", "route": "#/profiles?profile=qwen3-32b-split", "status": st,
			"click":     []any{"aside.side button[data-act=delete]"},
			"page":      []string{"kind: script", "def plan(ctx):", `return "x"`, "- node-a"},
			"notOnPage": []string{`\n`, `\"`}},
	}})

	// a save: the dry run, the dialog with a comment, the write (no actor header)
	save := map[string]any{}
	for k, v := range fetch {
		save[k] = v
	}
	save["PUT /api/config/profiles/img-cmd"] = map[string]any{"changed": true, "revision": 413, "diff": []any{map[string]any{"path": "profiles.img-cmd.needs_mib", "old": 7000, "new": 8000}}}
	save["GET /api/config/profiles/qwen3-32b"] = map[string]any{"revision": 412, "profile": map[string]any{"model": "qwen3-32b-Q4_K_M.gguf"}}
	save["DELETE /api/config/profiles/qwen3-32b"] = map[string]any{"changed": true, "revision": 413, "diff": []any{map[string]any{"path": "profiles.qwen3-32b", "old": map[string]any{}}}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": save, "cases": []any{
		map[string]any{"name": "profiles: save with a comment", "route": "#/profiles/img-cmd", "status": st,
			"click":        []any{"button[data-save]", map[string]any{"type": "textarea[aria-label=Comment]", "value": "more memory"}, "div.dlg-foot button.pri"},
			"fetchedQuery": []string{`^PUT /api/config/profiles/img-cmd\?dry_run=1 \{"profile":\{.*\}\}$`, `^PUT /api/config/profiles/img-cmd \{"profile":\{.*\},"comment":"more memory"\}$`},
			"noHeader":     []string{"X-Actor"}},
	}})
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": save, "cases": []any{
		map[string]any{"name": "profiles: delete from the panel", "route": "#/profiles?profile=qwen3-32b", "status": st,
			"click":        []any{"button[data-act=delete]", map[string]any{"type": "textarea[aria-label=Comment]", "value": "not used"}, "div.dlg-foot button.pri"},
			"fetchedQuery": []string{`^DELETE /api/config/profiles/qwen3-32b\?dry_run=1`, `^DELETE /api/config/profiles/qwen3-32b$`},
			"noHeader":     []string{"X-Actor"}},
	}})
}

// withProgram adds img-cmd, a profile of kind command, to the configuration
// a page reads.
func withProgram(fetch map[string]any) {
	fetch["/api/config"].(map[string]any)["profiles"].(map[string]any)["img-cmd"] = map[string]any{
		"kind": "command", "cmd": "img-server --port ${PORT}", "needs_mib": 7000, "check_endpoint": "/v1/models"}
}

// A profile of a kind this version does not run is kept as stored: the
// Profiles page says so and gives why, offers Export (the profile as it is
// stored, in the shape of a configuration document) and Delete and nothing
// else, and its editor and its copy do not open. No picker offers it.
func TestUINextKeptProfileReadOnly(t *testing.T) {
	fetch := fixtureAnswers(t, []string{"--catalog"}, "/api/profiles", "/api/models", "/api/config", "/api/config/schema", "/api/status")
	st := fetch["/api/status"]
	why := `profile "old:32k": kind: built-in llama profiles were removed; this version runs kind script and command. It is kept as stored: export or delete it.`
	list := fetch["/api/profiles"].(map[string]any)
	list["profiles"] = append(list["profiles"].([]any), map[string]any{"id": "old:32k", "kind": "", "model": "Qwen3-14B-Q4_K_M.gguf", "ctx": 32768, "aliases": []any{},
		"generated": false, "stage": "production", "stage_set": true, "shown_name": "old:32k",
		"plan": map[string]any{"action": "reject", "would_start": false, "nodes": []any{}, "reason": why, "instance": ""}})
	spec := map[string]any{"model": "Qwen3-14B-Q4_K_M.gguf", "ctx": 32768}
	fetch["/api/config"].(map[string]any)["profiles"].(map[string]any)["old:32k"] = spec
	one := "/api/config/profiles/old%3A32k"
	fetch["GET "+one] = map[string]any{"revision": 412, "id": "old:32k", "profile": spec}
	fetch["DELETE "+one] = map[string]any{"changed": true, "revision": 413, "diff": []any{map[string]any{"path": "profiles.old:32k", "old": spec}}}
	export := "data:application/json;charset=utf-8,%7B%0A%20%20%22profiles%22%3A%20%7B%0A%20%20%20%20%22old%3A32k%22%3A%20%7B"
	acts := []string{"aside.side [data-act=edit]", "aside.side [data-act=copy]", "aside.side [data-act=promote]", "aside.side [data-act=demote]", "aside.side [data-act=compare]"}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": []any{
		map[string]any{"name": "kept: the row", "route": "#/profiles?q=old", "status": st, "expect": []string{"old:32k", "No longer runs"}},
		map[string]any{"name": "kept: the panel, Export and Delete only", "route": "#/profiles?profile=old:32k", "status": st,
			"page":    []string{"Kept as stored", "No longer runs", "built-in llama profiles were removed", "export or delete it", "Export", "Delete"},
			"pageHas": []string{"aside.side a[data-act=export][download='old_32k.json'][href^='" + export + "']", "aside.side button[data-act=delete]"}, "pageNone": acts},
		map[string]any{"name": "kept: no editor", "route": "#/profiles/old:32k", "status": st, "expect": []string{"cannot be edited or copied"}, "none": []string{"button[data-save]"}},
		map[string]any{"name": "kept: no copy", "route": "#/profiles/new?from=old:32k", "status": st, "expect": []string{"cannot be edited or copied"}, "none": []string{"button[data-save]"}},
		map[string]any{"name": "kept: not in the Placement preview", "route": "#/placement?q=old", "status": st, "absent": []string{"old:32k"}},
		map[string]any{"name": "kept: delete", "route": "#/profiles?profile=old:32k", "status": st,
			"click":        []any{"button[data-act=delete]", map[string]any{"type": "textarea[aria-label=Comment]", "value": "exported"}, "div.dlg-foot button.pri"},
			"fetchedQuery": []string{`^DELETE ` + one + `\?dry_run=1`, `^DELETE ` + one + `$`}},
	}})
}
