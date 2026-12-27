package api

import "testing"

// The editor's Engine select (a nullable enum): an empty first option,
// "Default for this kind (llama/generic)", is chosen while the profile names
// no engine, for a llama and for a command profile alike (the select never
// shows llama for a command profile that has no engine); a profile with
// engine: llama shows llama. An untouched select sends no engine key; the
// empty option picked on a profile with an engine sends none either (the
// PUT replaces the profile, so the engine is cleared).
func TestUINextProfileEngineSelect(t *testing.T) {
	fetch := fixtureAnswers(t, []string{"--catalog"}, "/api/profiles", "/api/models", "/api/config", "/api/config/schema", "/api/status")
	st := fetch["/api/status"]
	cfg := fetch["/api/config"].(map[string]any)
	profs := cfg["profiles"].(map[string]any)
	profs["img-cmd"] = map[string]any{"kind": "command", "cmd": "img-server --port ${PORT}", "needs_mib": 7000, "check_endpoint": "/v1/models"}
	explicit := map[string]any{}
	for k, v := range profs["gemma-4-12b"].(map[string]any) {
		explicit[k] = v
	}
	explicit["engine"] = "llama"
	profs["gemma-explicit"] = explicit

	const sel = "section.prf-esec[data-sec=identity] select[id^=f-engine-]"
	const dflt = "Default for this kind (llama/generic)"
	cases := []any{
		map[string]any{"name": "engine: llama profile without engine", "route": "#/profiles/gemma-4-12b", "status": st,
			"expect": []string{"Engine", dflt}, "has": []string{sel + ` option[value=""][selected]`}, "none": []string{sel + " option[value=llama][selected]"}},
		map[string]any{"name": "engine: command profile without engine", "route": "#/profiles/img-cmd", "status": st,
			"expect": []string{"Engine", dflt}, "has": []string{sel + ` option[value=""][selected]`, sel + " option[value=generic]"},
			"none": []string{sel + " option[value=llama][selected]", sel + " option[value=generic][selected]"}},
		map[string]any{"name": "engine: profile with engine llama", "route": "#/profiles/gemma-explicit", "status": st,
			"has": []string{sel + " option[value=llama][selected]"}, "none": []string{sel + ` option[value=""][selected]`}},
	}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": fetch, "cases": cases})

	// the saves: untouched, no engine key; engine: llama kept; the empty
	// option on an explicit engine, no engine key
	save := map[string]any{}
	for k, v := range fetch {
		save[k] = v
	}
	ok := map[string]any{"changed": true, "revision": 413, "diff": []any{}}
	for _, id := range []string{"gemma-4-12b", "img-cmd", "gemma-explicit"} {
		save["PUT /api/config/profiles/"+id] = ok
	}
	saveClicks := func(pre ...any) []any {
		return append(pre, "button[data-save]", map[string]any{"type": "textarea[aria-label=Comment]", "value": "c"}, "div.dlg-foot button.pri")
	}
	engineSelect := "section.prf-esec[data-sec=identity] select[id^=f-engine-]"
	for _, c := range []map[string]any{
		{"name": "engine: untouched llama profile sends no engine", "route": "#/profiles/gemma-4-12b", "click": saveClicks(),
			"fetchedQuery": []string{`^PUT /api/config/profiles/gemma-4-12b \{"profile":\{.*\},"comment":"c"\}$`},
			"notFetched":   []string{`^PUT /api/config/profiles/gemma-4-12b.*"engine"`}},
		{"name": "engine: untouched command profile sends no engine", "route": "#/profiles/img-cmd", "click": saveClicks(),
			"fetchedQuery": []string{`^PUT /api/config/profiles/img-cmd \{"profile":\{.*"kind":"command".*\},"comment":"c"\}$`},
			"notFetched":   []string{`^PUT /api/config/profiles/img-cmd.*"engine"`}},
		{"name": "engine: explicit llama is kept", "route": "#/profiles/gemma-explicit", "click": saveClicks(),
			"fetchedQuery": []string{`^PUT /api/config/profiles/gemma-explicit \{"profile":\{.*"engine":"llama".*\},"comment":"c"\}$`}},
		{"name": "engine: the empty option clears an explicit engine", "route": "#/profiles/gemma-explicit",
			"click":        saveClicks(map[string]any{"type": engineSelect, "value": ""}),
			"fetchedQuery": []string{`^PUT /api/config/profiles/gemma-explicit \{"profile":\{.*\},"comment":"c"\}$`},
			"notFetched":   []string{`^PUT /api/config/profiles/gemma-explicit.*"engine"`}},
	} {
		c["status"] = st
		uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": save, "cases": []any{c}})
	}
}
