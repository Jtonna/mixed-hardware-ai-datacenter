package api

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// scriptEditJS runs js in node with core/scriptedit.js imported as E and
// gives what it prints.
func scriptEditJS(t *testing.T, js string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	_, here, _, _ := runtime.Caller(0)
	mod := "file:///" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(filepath.Dir(here), "ui", "next", "core", "scriptedit.js")), "/")
	out, err := exec.Command(node, "--input-type=module", "-e", "import * as E from '"+mod+"';\n"+js).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return string(out)
}

// The text a new script profile starts with is a script the runtime takes,
// and once its TODO lines are filled in the check plans it.
func TestUIScriptEditorSkeleton(t *testing.T) {
	src := scriptEditJS(t, `process.stdout.write(E.skeleton('toy'))`)
	if err := script.Check(src); err != nil {
		t.Fatalf("the skeleton does not pass the runtime's check: %v\n%s", err, src)
	}
	if err := script.Check(scriptEditJS(t, `process.stdout.write(E.skeleton(''))`)); err != nil {
		t.Fatalf("the skeleton with no engine: %v", err)
	}
	if low := strings.ToLower(src); strings.Contains(low, "llama") || strings.Contains(low, "gguf") {
		t.Fatalf("the skeleton names an engine of its own:\n%s", src)
	}
	se := newScriptDelEnv(t)
	filled := strings.NewReplacer(`program = "TODO"`, `program = "server"`, "8192", "100", "ram_mib = 1024", "ram_mib = 10").Replace(src)
	if m := se.check("new", toySpec(filled, nil)); msgs(m) != "[]" || checkedPlan(m)["action"] != "start" {
		t.Fatalf("the filled-in skeleton: %v", m)
	} else { // what the page's plan table reads, as the server names it
		roles, _ := checkedPlan(m)["script"].(map[string]any)["roles"].([]any)
		role, _ := roles[0].(map[string]any)
		for _, k := range []string{"name", "node_name", "engine", "build", "program", "serves", "device_mib", "ram_mib", "free_device_mib", "free_ram_mib", "fits"} {
			if _, ok := role[k]; !ok {
				t.Errorf("a role of the check has no %s: %v", k, role)
			}
		}
	}
}

func TestUIScriptEditorTexts(t *testing.T) {
	got := scriptEditJS(t, `
const text = 'a\n  b\n\n\tc';
console.log(JSON.stringify({
  place: [E.placeOf('profile.star:3:5'), E.placeOf('@images//lib/sizes.star:12:9'), E.placeOf('profile.star:7'), E.placeOf(''), E.placeOf(undefined)],
  span: [1, 2, 3, 4, 9].map(n => text.slice(...E.lineSpan(text, n))),
  indent: [E.indentAt(text, 1), E.indentAt(text, 5), E.indentAt(text, 3), E.indentAt(text, text.length)],
  rows: E.optionRows({n: 30, s: '30', b: false}),
  same: E.optionValues(E.optionRows({n: 30, s: '30', b: false, f: 0.5})),
  bad: E.optionValues([{name: 'a', type: 'number', text: 'x'}, {name: '', type: 'text', text: ''}, {name: 'c', type: 'text', text: ''}, {name: 'c ', type: 'text', text: '1'}, {name: 'd', type: 'number', text: ''}]).errors,
  none: E.optionValues([]),
  versions: E.scriptVersions([{id: 4, after: {script: 'b'}, before: {script: 'b'}}, {id: 3, after: {script: 'b'}, before: {script: 'a'}}, {id: 2, before: {script: 'x'}}, {id: 1, after: {script: 'a'}, before: null}]).map(v => v.id),
}))`)
	want := `{"place":[{"line":3,"file":""},{"line":12,"file":"@images//lib/sizes.star"},{"line":7,"file":""},null,null],` +
		`"span":["a","  b","","\tc","\tc"],"indent":["","  "," ","\t"],` +
		`"rows":[{"name":"n","type":"number","text":"30"},{"name":"s","type":"text","text":"30"},{"name":"b","type":"yesno","text":"false"}],` +
		`"same":{"options":{"n":30,"s":"30","b":false,"f":0.5},"errors":["","","",""]},` +
		`"bad":["Enter a number.","An option needs a name.","","The name c is used twice.","Enter a number."],"none":{"errors":[]},"versions":[3,1]}`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// The script editor (views/profiles/script.js) against the fixture's
// answers: every state its page has, and what each save sends.
func TestUINextScriptEditor(t *testing.T) {
	get, base := fixtureStart(t, "--catalog", "--scripts")
	var one struct {
		Profile map[string]any `json:"profile"`
	}
	get("/api/config/profiles/image-maker", &one)
	stored := one.Profile["script"].(string)
	q := func(v string) string { // v as JSON.stringify writes it, for a regexp
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		e.Encode(v)
		return regexp.QuoteMeta(strings.TrimSpace(b.String()))
	}
	const (
		text    = "textarea[aria-label=Script]"
		check   = "button[data-check]"
		save    = "button[data-save]"
		confirm = "div.dlg-foot button.pri"
		steps   = "div.sed-opt[data-opt=steps] input[aria-label=Value]"
	)
	typed := func(sel, v string) map[string]any { return map[string]any{"type": sel, "value": v} }
	why := typed("textarea[aria-label=Comment]", "why")
	edited := stored + "# a note\n"
	noSave := []string{"^(PUT|POST) /api/config/profiles"}
	cases := []any{
		map[string]any{"name": "opened", "route": "#/profiles/image-maker",
			"expect": []string{"Script profile", "image-maker", "Production", "Loaded", "read at revision 412", "Not checked yet",
				"A queued request takes the new script at once; a loaded copy keeps its script until its next load.", "A rollback restores the whole configuration, not this profile alone.",
				"Not pinned: follows the active build (b214)", "2026.4 · active · tested", "Idle time before unload"},
			"absent": []string{"Unsaved edits", "Model file", "Context size", "Command"},
			"has":    []string{"button[data-copy]", "div.sed-pin[data-engine=images]", save},
			"values": map[string]any{text: stored, steps: "30"}, "notFetched": []string{"^(PUT|POST|PATCH|DELETE) "}},
		map[string]any{"name": "a test profile has no copy button", "route": "#/profiles/big-chat", "expect": []string{"Test", "Not loaded"}, "none": []string{"button[data-copy]"}},
		map[string]any{"name": "the plan after a check", "route": "#/profiles/image-maker", "click": []any{check},
			"expect":       []string{"Would start now", "zone-5", "image-server", "images 2026.3", "A copy is loaded now (ready)", "Pinned: images 2026.3", "Checked against revision 412", "Checked as it is now."},
			"has":          []string{"div[data-result=plan] tr[data-role=serve]"},
			"none":         []string{"[data-stale]"},
			"fetchedQuery": []string{`^POST /api/config/check-profile \{"id":"image-maker","profile":\{.*"script":` + q(stored)}, "notFetched": noSave},
		map[string]any{"name": "a plan on three zones", "route": "#/profiles/big-chat", "click": []any{check},
			"expect": []string{"Would make room first", "It would unload gemma-4-12b.", "takes the requests"}, "count": map[string]any{"tr[data-role]": 3}},
		map[string]any{"name": "an edit makes the check out of date", "route": "#/profiles/image-maker", "click": []any{check, typed(text, edited)},
			"expect": []string{"the result is out of date", "Unsaved edits", "Not checked as it is now."}, "has": []string{"[data-stale]", "div.sed-res.old"}},
		map[string]any{"name": "an error selects its line", "route": "#/profiles/broken-script", "click": []any{check, "button[data-line]"},
			"expect": []string{"The script fails at line 6: context 65536 is more"}, "focused": text,
			"selected": `        fail("context %s is more than the model was trained for" % size)`},
		map[string]any{"name": "an error in a library has no jump", "route": "#/profiles/library-error", "click": []any{check},
			"expect": []string{"The script fails in the library @images//sizes.star, line 12: need_for"}, "none": []string{"button[data-line]"}},
		map[string]any{"name": "needs a tool run", "route": "#/profiles/needs-tool", "click": []any{check},
			"expect": []string{"Needs a tool run.", "save the profile at stage test"}, "has": []string{"[data-result=tool]"}, "none": []string{"[data-result=error]"}},
		map[string]any{"name": "a pin the store does not hold", "route": "#/profiles/old-pin",
			"expect": []string{"The store has no build b150 of chat", "The store has no build 1.0 of voices", "b150 · missing"}, "count": map[string]any{"[data-missing]": 2}},
		map[string]any{"name": "a name used twice is an error in place and nothing is sent", "route": "#/profiles/image-maker",
			"click":  []any{"button[data-add-option]", typed("div.sed-opt[data-i=3] input[data-oname]", "steps"), check, save},
			"expect": []string{"The name steps is used twice."}, "notFetched": append([]string{"check-profile"}, noSave...)},
		map[string]any{"name": "Enter keeps the indent", "route": "#/profiles/image-maker", "click": []any{typed(text, "def plan(req, fleet):\n    x = 1")}, "keys": []any{"Enter"},
			"values": map[string]any{text: "def plan(req, fleet):\n    x = 1\n    "}},
		// a save sends the whole profile: untouched text byte for byte, each
		// option as its own type, and the fields the page does not change
		map[string]any{"name": "a save", "route": "#/profiles/image-maker", "click": []any{typed(steps, "40"), save, why, confirm},
			"fetchedQuery": []string{
				`^PUT /api/config/profiles/image-maker\?dry_run=1 `,
				`^PUT /api/config/profiles/image-maker \{"profile":\{"kind":"script","script":` + q(stored) + `,"options":\{"steps":40,"size":"1024","preview":true\},"engines":\{"images":"2026.3"\},` +
					`"stage":"production","description":"Pictures from a text, one at a time.","aliases":\["pictures"\],"ttl":"15m0s"\},"comment":"why"\}$`},
			"sentHeader": []string{"^If-Match: 412$"}, "hash": "#/profiles?profile=image-maker"},
		map[string]any{"name": "a save of an unchecked text says so", "route": "#/profiles/image-maker", "click": []any{typed(text, edited), save},
			"page": []string{"This text was not checked"}, "pageHas": []string{"[data-unchecked]"}},
		map[string]any{"name": "the review shows the changed lines, and the whole texts under Show all", "route": "#/profiles/image-maker",
			"click":     []any{typed(steps, "40"), typed("div.sed-opt[data-opt=size] input[aria-label=Value]", "2048"), typed(text, strings.Replace(stored, `"image-server"`, `"<b>other</b>"`, 1)), save},
			"page":      []string{"11 unchanged lines", `"<b>other</b>"`, "Show all"},
			"pageCount": map[string]int{".dl-l.del": 1, ".dl-l.add": 1, ".dl-l": 8, ".dl-gap": 2, ".dl-all .old": 1, ".dl-all .new": 1, ".diff-row": 3, ".diff-row.lines": 1},
			"pageNone":  []string{".dl b", ".dl-all b"}},
		map[string]any{"name": "Audit shows the changed lines", "route": "#/audit?target=image-maker", "click": []any{".ev a[aria-expanded=false]"},
			"expect": []string{"profiles.image-maker.options.steps", "5 unchanged lines", "Show all"},
			"count":  map[string]int{".dl-l.del": 2, ".dl-l.add": 2, ".diff-row": 2, ".diff-row.lines": 1}},
		map[string]any{"name": "a save of a checked text", "route": "#/profiles/image-maker", "click": []any{typed(text, edited), check, save}, "pageNone": []string{"[data-unchecked]"}},
		map[string]any{"name": "a save after a failed check says so", "route": "#/profiles/broken-script", "click": []any{typed("div.sed-opt input[aria-label=Value]", "70000"), check, save},
			"page": []string{"did not end in a plan that can run"}},
		// a newer revision: the change is shown, the text stays, and so does
		// the revision it was read at
		map[string]any{"name": "a conflict keeps the text", "route": "#/profiles/shared-edit", "click": []any{typed(text, edited), save, "div.dlg-foot button"},
			"values": map[string]any{text: edited}, "expect": []string{"read at revision 412", "Unsaved edits"}},
		map[string]any{"name": "a conflict shows the newer change", "route": "#/profiles/shared-edit", "click": []any{typed(text, edited), save},
			"page": []string{"Someone else changed the configuration first", "profiles.shared-edit.options.context", "room for a longer context"}},
		map[string]any{"name": "leaving asks first", "route": "#/profiles/image-maker", "click": []any{typed(text, edited), map[string]any{"type": steps, "value": "31"}}, "back": 1,
			"page": []string{"Leave without saving?"}, "hash": "#/profiles/image-maker", "values": map[string]any{text: edited}},
		// new profiles start at stage test
		map[string]any{"name": "new: the kind picks the form", "route": "#/profiles/new", "click": []any{typed("section[data-sec=identity] select", "script")},
			"hash": "#/profiles/new?kind=script", "expect": []string{"New script profile", "Test"}},
		map[string]any{"name": "new: the skeleton", "route": "#/profiles/new?kind=script", "click": []any{typed("select[aria-label=Engine]", "images"), typed("input[data-pname]", "fresh"), save, why, confirm},
			"fetchedQuery": []string{`^POST /api/config/profiles \{"id":"fresh","profile":\{"kind":"script","stage":"test","script":".*engine\(\\"images\\"\).*"\},"comment":"why"\}$`}, "hash": "#/profiles?profile=fresh"},
		map[string]any{"name": "new: a name is needed to save, not to check", "route": "#/profiles/new?kind=script", "click": []any{check, save},
			"expect": []string{"A profile needs a name.", "Would start now"}, "notFetched": noSave},
		map[string]any{"name": "a copy", "route": "#/profiles/new?from=image-maker", "click": []any{save, why, confirm},
			"fetchedQuery": []string{`^POST /api/config/profiles \{"id":"image-maker-copy","profile":\{"kind":"script","script":` + q(stored) + `,.*"stage":"test"`},
			"notFetched":   []string{`^POST /api/config/profiles .*"aliases"`}},
		map[string]any{"name": "Save as a test copy takes the text of the page", "route": "#/profiles/image-maker", "click": []any{typed(text, edited), "button[data-copy]"},
			"hash": "#/profiles/new?from=image-maker", "expect": []string{"copied from", "Unsaved edits", "Test"}, "values": map[string]any{text: edited, "input[data-pname]": "image-maker-test"}},
		map[string]any{"name": "a test copy leaves the aliases with the profile they are of", "route": "#/profiles/image-maker", "click": []any{"button[data-copy]", save, why, confirm},
			"fetchedQuery": []string{`^POST /api/config/profiles \{"id":"image-maker-test","profile":\{.*"stage":"test"`}, "notFetched": []string{`^POST /api/config/profiles .*"aliases"`}},
		map[string]any{"name": "earlier versions", "route": "#/profiles/image-maker", "click": []any{"button[data-versions]"},
			"expect": []string{"Revision 405", "in the box now", "Revision 380", "first version"}, "absent": []string{"Revision 398"}, "count": map[string]any{"div.sed-ver": 2},
			"fetchedQuery": []string{`^GET /api/audit\?section=profiles&target=image-maker`}},
		map[string]any{"name": "an earlier version goes into the editor", "route": "#/profiles/image-maker", "click": []any{"button[data-versions]", "div.sed-ver[data-rev=380] button"},
			"expect": []string{"Unsaved edits"}, "values": map[string]any{text: strings.Replace(strings.Replace(stored, `"image-server"`, `"image-server-old"`, 1), "time, on the zone with the most room.", "time.", 1)}, "notFetched": noSave},
	}
	for _, c := range cases {
		c.(map[string]any)["status"] = "fetch"
	}
	uiExec(t, map[string]any{"shell": "next", "app": true, "base": base, "passWrites": []string{"^POST /api/config/check-profile", "^(PUT|POST) /api/config/profiles"}, "cases": cases})
	editorFollowUps(t, get, base)
	// the Models page's panel sends a script to this page
	models := map[string]any{"version": 1, "models": []any{map[string]any{"key": "x.bin", "file": "x.bin", "kind": "llama", "exists": true, "size_bytes": 1, "name": "X", "state": "not_loaded",
		"profiles": []any{map[string]any{"id": "big-chat", "stage": "production", "stage_set": true, "plan": map[string]any{"action": "start"}}}, "profile_count": 1,
		"instances": []any{}, "measured": []any{}, "loads": map[string]any{"count": 0, "recent": []any{}}}}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "base": base, "fetch": map[string]any{"/api/models": models}, "cases": []any{
		map[string]any{"name": "the Models panel", "route": "#/models?model=x.bin", "status": "fetch", "width": 1536, "click": []any{"aside.side tr[data-profile=big-chat] button[data-act=edit]"},
			"hash": "#/profiles/big-chat", "expect": []string{"Script profile", "Not checked yet"}}}})
}

// What the server refuses is shown where it belongs, a redraw leaves the
// keyboard where it was, and "Re-apply" after a conflict asks before it
// replaces a newer change of the same profile.
func editorFollowUps(t *testing.T, get func(string, any), base string) {
	const (
		text    = "textarea[aria-label=Script]"
		check   = "button[data-check]"
		save    = "button[data-save]"
		confirm = "div.dlg-foot button.pri"
		tick    = "input[data-over]"
	)
	typed := func(sel, v string) map[string]any { return map[string]any{"type": sel, "value": v} }
	why := typed("textarea[aria-label=Comment]", "why")
	opt := func(i, control string) string { return "div.sed-opt[data-i=" + i + "] " + control }
	refused := []any{`profile "image-maker": script: profile.star:2: this text cannot be read`, `profile "image-maker": ttl: must be at least 0`}
	refusedSave := map[string]any{"/api/config/profiles/image-maker": map[string]any{"$status": 400, "$body": map[string]any{"error": map[string]any{
		"message": "the configuration is invalid", "type": "invalid_config", "messages": refused}}}}
	refusedCheck := map[string]any{"/api/config/check-profile": map[string]any{"id": "image-maker", "revision": 412, "messages": refused, "plan": nil}}
	shown := []string{"The server does not accept this profile.", "this text cannot be read", "must be at least 0"}

	// conflict: the configuration is at revision 413, where newer changed the
	// profile, and the page read it at 412: a write with another If-Match
	// than 413 meets the conflict, one with 413 answers diff
	conflict := func(id string, newer func(map[string]any), diff ...any) map[string]any {
		read := func() map[string]any {
			var c map[string]any
			get("/api/config", &c)
			c["profiles"].(map[string]any)["speech"] = map[string]any{"kind": "command", "cmd": "server --port ${PORT}", "needs_mib": 9100}
			return c
		}
		now := read()
		now["revision"] = 413
		newer(now["profiles"].(map[string]any)[id].(map[string]any))
		return map[string]any{
			"/api/config": map[string]any{"$after": "^PUT ", "$before": read(), "$then": now},
			"/api/config/profiles/" + id: map[string]any{"$sent": "^If-Match: 413$",
				"$else": map[string]any{"$status": 409, "$body": map[string]any{"error": map[string]any{"type": "stale_revision", "message": "newer", "current_revision": 413}}},
				"$then": map[string]any{"revision": 413, "changed": true, "dry_run": true, "diff": diff, "warnings": []any{}, "restart_required": []any{}}}}
	}
	context := func(p map[string]any) { p["options"].(map[string]any)["context"] = 16384 }
	larger := func(p map[string]any) { p["needs_mib"] = 12000 }
	row := func(path string, old, now any) any { return map[string]any{"path": path, "old": old, "new": now} }
	theirs := row("profiles.shared-edit.options.context", 16384, 8192)
	mine := row("profiles.shared-edit.script", "a", "b")
	need := row("profiles.speech.needs_mib", 12000, 9100)
	const saved, savedForm = `^PUT /api/config/profiles/shared-edit \{`, `^PUT /api/config/profiles/speech \{`
	reapply := []any{typed(text, "b"), save, confirm}
	steps := func(more ...any) []any { return append(append([]any{}, reapply...), more...) }

	cases := []any{
		map[string]any{"name": "a new pin keeps the keyboard on it", "route": "#/profiles/image-maker", "click": []any{typed("div.sed-pin[data-engine=images] select", "2026.4")},
			"focused": "select#pin-images", "expect": []string{"Unsaved edits"}},
		map[string]any{"name": "a new option type keeps the keyboard on it", "route": "#/profiles/image-maker", "click": []any{typed(opt("1", "select[aria-label=Type]"), "number")},
			"focused": opt("1", "select[aria-label=Type]"), "expect": []string{"Unsaved edits"}},
		map[string]any{"name": "Remove goes on to the option after it", "route": "#/profiles/image-maker", "click": []any{opt("0", "button[data-remove]")},
			"focused": opt("0", "button[data-remove]"), "count": map[string]int{"div.sed-opt": 2}},
		map[string]any{"name": "Remove of the last one goes to the one before", "route": "#/profiles/image-maker", "click": []any{opt("2", "button[data-remove]")},
			"focused": opt("1", "button[data-remove]")},
		map[string]any{"name": "Remove of the only one goes to Add", "route": "#/profiles/shared-edit", "click": []any{opt("0", "button[data-remove]")},
			"focused": "button[data-add-option]", "count": map[string]int{"div.sed-opt": 0}},

		map[string]any{"name": "a refused save says why in the review", "route": "#/profiles/image-maker", "fetch": refusedSave, "click": []any{typed(text, "x = 1\ny = 2"), save},
			"page": []string{"The server did not accept this.", "Nothing was saved.", "this text cannot be read"}},
		map[string]any{"name": "a refused save is shown in the editor, the text kept", "route": "#/profiles/image-maker", "fetch": refusedSave,
			"click": []any{typed(text, "x = 1\ny = 2"), save, confirm, "button[data-line]"}, "expect": append([]string{"Unsaved edits"}, shown...),
			"focused": text, "selected": "y = 2", "values": map[string]any{text: "x = 1\ny = 2"}, "notFetched": []string{`^PUT /api/config/profiles/image-maker \{`}},
		map[string]any{"name": "a check that returns messages", "route": "#/profiles/image-maker", "fetch": refusedCheck, "click": []any{typed(text, "x = 1\ny = 2"), check, "button[data-line]"},
			"expect": shown, "absent": []string{"Would start now"}, "focused": text, "selected": "y = 2"},

		map[string]any{"name": "Re-apply shows the newer value it would replace and waits", "route": "#/profiles/shared-edit", "fetch": conflict("shared-edit", context, theirs, mine),
			"click": steps(why), "page": []string{"Someone else changed this after you read it.", "Replace their newer values with mine.", "on top of revision 413"},
			"pageHas": []string{tick, confirm + "[disabled]"}, "pageCount": map[string]int{".diff": 2}, "notFetched": []string{saved}},
		map[string]any{"name": "Re-apply saves once that is ticked", "route": "#/profiles/shared-edit", "fetch": conflict("shared-edit", context, theirs, mine),
			"click": steps(why, tick, confirm), "fetchedQuery": []string{saved}, "sentHeader": []string{"^If-Match: 413$"}},
		map[string]any{"name": "Re-apply does not ask about a change of another profile", "route": "#/profiles/shared-edit", "fetch": conflict("shared-edit", func(map[string]any) {}, mine),
			"click": steps(why, confirm), "pageNone": []string{tick}, "fetchedQuery": []string{saved}},
		map[string]any{"name": "a review closed after Re-apply leaves the next save at the revision read", "route": "#/profiles/shared-edit", "fetch": conflict("shared-edit", context, theirs, mine),
			"click": steps("div.dlg-foot button", save), "page": []string{"Someone else changed the configuration first", "You started from revision 412; it is now revision 413."},
			"pageNone": []string{tick}, "values": map[string]any{text: "b"}},
		// the same in the form of a profile that is not a script
		map[string]any{"name": "Re-apply asks in the ordinary form too", "route": "#/profiles/speech", "fetch": conflict("speech", larger, need),
			"click": []any{save, confirm, why}, "page": []string{"Someone else changed this after you read it."},
			"pageHas": []string{"section.prf-editor", tick, confirm + "[disabled]"}, "pageNone": []string{text}, "notFetched": []string{savedForm}},
		map[string]any{"name": "Re-apply saves the ordinary form once that is ticked", "route": "#/profiles/speech", "fetch": conflict("speech", larger, need),
			"click": []any{save, confirm, why, tick, confirm}, "fetchedQuery": []string{savedForm}, "sentHeader": []string{"^If-Match: 413$"}},
	}
	for _, c := range cases {
		c.(map[string]any)["status"] = "fetch"
	}
	uiExec(t, map[string]any{"shell": "next", "app": true, "base": base, "cases": cases})
}
