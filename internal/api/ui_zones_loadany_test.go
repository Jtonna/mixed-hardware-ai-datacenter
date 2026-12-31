package api

import "testing"

// Load a model from the Zones page (views/zones.js askLoad). The page's own
// "Load a model" button (data-act=load, beside Create new zone) opens a
// dialog that asks for the profile, reads its plan (POST /api/plan
// {"model"}): its verdict, its memory line and the zones it goes on by name;
// then Load sends POST /api/load with the same body and the comment. No zones
// can be named: where a model goes is the profile's business. Every load goes
// through core/modelactions.js behind this dialog and its required comment
// (ui/README.md rule 2).

// loadFetch: the zones fixture with profiles, one of them of a kind this
// version does not run, and the given answers to the plan and the load.
func loadFetch(extra map[string]any) map[string]any {
	f := znFetch(znFleet(), true)
	f["/api/profiles"] = map[string]any{"profiles": []any{
		map[string]any{"id": "alpha", "kind": "script"},
		map[string]any{"id": "gamma", "kind": "script"},
		map[string]any{"id": "bench-gamma-2048", "kind": "script", "generated": true},
		map[string]any{"id": "old-gamma", "kind": "", "model": "gamma-4b", "ctx": 8192},
	}}
	for k, v := range extra {
		f[k] = v
	}
	return f
}

// the plan of a load: the scheduler picked node-d (by its id)
var loadStart = map[string]any{"model": "gamma", "action": "start", "placement": []any{map[string]any{"id": znMac(4), "budget_mib": 13100}},
	"need_mib": 3900, "fit_need_mib": 4095, "tight_fit": true, "warning": "", "reason": ""}

func loadTyped(sel, v string) map[string]any { return map[string]any{"type": sel, "value": v} }

// open the dialog and choose gamma
func loadClicks(more ...any) []any {
	return append([]any{"button[data-act=load]", loadTyped("select[data-field=profile]", "gamma")}, more...)
}

const loadPlanCall, loadCall = `^POST /api/plan \{"model":"gamma"\}$`, `^POST /api/load \{"model":"gamma"\}$`

func TestAnswer4_ZonesLoadNamesNoZones(t *testing.T) {
	st := znStatus(znFleet())
	uiExec(t, znSpec(loadFetch(map[string]any{"POST /api/plan": loadStart, "POST /api/load": map[string]any{"msg": "loading", "model": "gamma"}}),
		map[string]any{"name": "load: the button", "route": "#/zones", "status": st, "width": 1600,
			"has": []string{"button[data-act=load]"}, "expect": []string{"Load a model"}},
		map[string]any{"name": "load: not in a zone's panel, nor beside it", "route": "#/zones/node-d", "status": st, "width": 1600,
			"pageNone": []string{"button[data-act=load]", "button[data-zp=load]", "select[data-zp=profile]"}},
		map[string]any{"name": "load: the profile first, no plan yet", "route": "#/zones", "status": st, "width": 1600,
			"click": []any{"button[data-act=load]"},
			"page":  []string{"Load a model", "Choose a profile first", "It goes where the profile and the scheduler place it"},
			"pageHas": []string{"div.dlg select[data-field=profile] option[value=gamma]", "div.dlg select[data-field=profile] optgroup option[value=bench-gamma-2048]",
				"button[data-go][disabled]"},
			"pageNone":   []string{"option[value=old-gamma]", "input[data-pick]", "div.dlg button[data-seg]"},
			"notFetched": []string{`^POST /api/plan`}},
		map[string]any{"name": "load: the plan", "route": "#/zones", "status": st, "width": 1600, "click": loadClicks(),
			"page":         []string{"Starts now", "Tight fit", "It fits: the load starts at once.", "Needs 4.0 GiB", "usable on the zones it picks 12.8 GiB", "It goes on node-d.", "Comment (required)"},
			"pageHas":      []string{"[data-verdict=start]", "[data-memory]", "[data-places]"},
			"notOnPage":    []string{"chosen zones", "Only these zones"},
			"fetchedQuery": []string{loadPlanCall}, "notFetched": []string{`^POST /api/load`}},
		map[string]any{"name": "load: then the load, same body", "route": "#/zones", "status": st, "width": 1600,
			"click":        loadClicks(loadTyped("textarea[data-field=comment]", "try it"), "button[data-go]"),
			"fetchedQuery": []string{loadPlanCall, loadCall}, "sentHeader": []string{`^X-Comment: try it$`}},
		map[string]any{"name": "load: a comment is required", "route": "#/zones", "status": st, "width": 1600,
			"click": loadClicks("button[data-go]"), "page": []string{"A comment is required."}, "notFetched": []string{`^POST /api/load`}},
	))
}

// No load is sent when it would do nothing (loaded already) or is refused;
// a refusal of the plan or of the load shows the server's sentence.
func TestUINextZonesLoadHeld(t *testing.T) {
	st := znStatus(znFleet())
	held := loadClicks(loadTyped("textarea[data-field=comment]", "x"), "button[data-go]")
	refuse := func(code int, msg, reason string) map[string]any {
		return map[string]any{"$status": code, "$body": map[string]any{"error": map[string]any{"code": code, "message": msg, "reason": reason, "type": "invalid_request_error"}}}
	}
	serve := map[string]any{"model": "gamma", "action": "serve", "placement": []any{map[string]any{"id": znMac(4), "budget_mib": 13100}}, "need_mib": 3900}
	uiExec(t, znSpec(loadFetch(map[string]any{"POST /api/plan": serve}),
		map[string]any{"name": "load: loaded already", "route": "#/zones", "status": st, "width": 1600, "click": held,
			"page": []string{"Already loaded", "It is loaded already."}, "pageHas": []string{"[data-verdict=serve]", "button[data-go][disabled]"},
			"notFetched": []string{`^POST /api/load`}},
	))
	reject := map[string]any{"model": "gamma", "action": "reject", "placement": []any{}, "need_mib": 3900, "required_mib": 4300,
		"reason": "gamma needs 4.2 GiB and no zone has it free"}
	uiExec(t, znSpec(loadFetch(map[string]any{"POST /api/plan": reject}),
		map[string]any{"name": "load: the plan rejects", "route": "#/zones", "status": st, "width": 1600, "click": held,
			"page":    []string{"Refused", "gamma needs 4.2 GiB and no zone has it free", "it would need 4.2 GiB with the margins"},
			"pageHas": []string{"[data-verdict=reject]", "button[data-go][disabled]"}, "pageNone": []string{"[data-places]"}, "notFetched": []string{`^POST /api/load`}},
	))
	uiExec(t, znSpec(loadFetch(map[string]any{"POST /api/plan": refuse(404, `unknown model "gamma"`, "unknown model")}),
		map[string]any{"name": "load: the plan is refused", "route": "#/zones", "status": st, "width": 1600, "click": loadClicks(),
			"page": []string{"The plan was refused:", `unknown model "gamma"`}, "pageHas": []string{"button[data-go][disabled]"}},
	))
	uiExec(t, znSpec(loadFetch(map[string]any{"POST /api/plan": loadStart, "POST /api/load": refuse(409, "gamma is held back", "backoff")}),
		map[string]any{"name": "load: the load is refused", "route": "#/zones", "status": st, "width": 1600, "click": held,
			"page": []string{"gamma is held back"}, "pageHas": []string{"div.dlg"}},
	))
}
