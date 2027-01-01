package api

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// v88 was refused (26 Nov): on the Models list a program's Needs cell read
// "~5.3 GB, set by hand" with "Runs only on host-1, which is excluded" under
// it, wider than its column, painted over Profiles and Last used; a file with
// one written need ran into its neighbour ("set by hand1 profile"). The fake
// DOM of ui-exec has no layout, so this measures the pages in a real headless
// Chrome (scripts/ui-layout.mjs): in every table row, the drawn text of each
// cell against the drawn text of every other cell of the row. Two text
// rectangles of different cells that intersect, or that share a line with
// less than 4 px between them, fail (OVERLAP); so does a page wider than the
// window (SIDEWAYS), text past its row (PAST), and from 720 px on, text past
// the card the row is seen through (CUT). The fixture: --models written (three
// programs whose plans reject with the long exclusion reason and whose need is
// written, a file with one written need, the range rows) and --long-names
// (Requests rows with live's longest names). Skipped without Chrome (UI_BROWSER
// or the usual install paths) and with -short.
func TestUILayoutNoOverlap(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: no browser")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	get, base := fixtureStart(t, "--models", "written", "--long-names")
	var models any
	get("/api/models", &models) // the server is up
	mdl := []string{".mdl .mr:not(.mr-h)"}
	cases := []map[string]any{
		{"name": "models", "route": "#/models", "rows": mdl, "minRows": 9},
		{"name": "models-panel-program", "route": "#/models?model=command:image-gen-fast", "rows": mdl},
		{"name": "models-panel-file", "route": "#/models?model=tinyllama-1.1b-chat-v1.0.Q4_K_M.gguf", "rows": mdl},
		{"name": "profiles", "route": "#/profiles", "minRows": 10},
		{"name": "profile-program", "route": "#/profiles?profile=image-gen-fast"},
		{"name": "requests", "route": "#/requests", "menu": "open", "widths": []int{1536, 1280}, "minRows": 10},
		{"name": "requests", "route": "#/requests", "menu": "closed", "minRows": 10},
	}
	for _, c := range cases {
		c["base"] = base
	}
	// build-92 (the lead's look at 390 px): the profile panel's facts are never
	// cut and every button of its foot is in the window; "Compare with…" stacks
	// its settings at 390, breaks no word and scrolls nothing sideways; a
	// button's label is the sans face everywhere, also in a figure cell. These
	// run on the profiles fixture (glm-4.5-air carries a long extra argument
	// list), each check throwing what it found.
	_, base2 := fixtureStart(t)
	_, base3 := fixtureStart(t, "--bench", "editors")
	_, base4 := fixtureStart(t, "--keys", "normal")
	panel := "#/profiles?profile=glm-4.5-air"
	cases = append(cases,
		map[string]any{"base": base2, "name": "profiles-fit", "route": "#/profiles?show=all", "widths": []int{1536, 1280, 390}, "js": layoutJSProfiles},
		map[string]any{"base": base2, "name": "profile-panel-narrow", "route": panel, "widths": []int{390, 1280}, "js": layoutJSPanel},
		map[string]any{"base": base2, "name": "profiles-toolbar", "route": "#/profiles?q=glm", "widths": []int{1536, 1280}, "js": layoutJSToolbar},
		map[string]any{"base": base2, "name": "profile-delete", "route": panel, "widths": []int{1280}, "height": 700, "js": layoutJSDelete},
		map[string]any{"base": base3, "name": "bench-new", "route": "#/benchmarks/new", "widths": []int{1536, 1280, 390}, "js": layoutJSOffCard},
		map[string]any{"base": base2, "name": "compare-narrow", "route": panel, "widths": []int{390, 1280}, "js": layoutJSCompare},
		map[string]any{"base": base2, "name": "test-profiles-button-faces", "route": "#/test-profiles", "widths": []int{1536}, "js": layoutJSFaces},
		// 5 Dec: a zone that hosts reads "Hosting · <models> · <host memory> ·
		// also a worker: N%" (the fixture's pod-01 and pod-03 host on their
		// console); the longer status stays in its cell on both zone lists
		map[string]any{"base": base2, "name": "zones-hosting", "route": "#/zones", "rows": []string{"div.fr[data-zone]"}, "minRows": 8},
		map[string]any{"base": base2, "name": "overview-hosting", "route": "#/overview", "rows": []string{"div.zr[data-zone]"}, "minRows": 6},
		// the access keys on a phone: the Can column had no width left and its
		// words were painted one letter per line over Expires
		map[string]any{"base": base4, "name": "mcp-key-narrow", "route": "#/mcp?key=ag_000000000001", "widths": []int{390}, "rows": []string{".mcp-scroll tbody tr"}, "minRows": 5},
	)
	b, _ := json.Marshal(cases)
	list := filepath.Join(t.TempDir(), "cases.json")
	if err := os.WriteFile(list, b, 0o644); err != nil {
		t.Fatal(err)
	}
	_, here, _, _ := runtime.Caller(0)
	cmd := exec.Command(node, filepath.Join(filepath.Dir(here), "..", "..", "scripts", "ui-layout.mjs"), list)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 3 {
		t.Skip("no Chrome: " + strings.TrimSpace(string(out)))
	}
	if err != nil {
		t.Fatalf("layout: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

// the shared part of the build-92 checks: wait for a selector, the text
// rectangles of an element, the button faces
const layoutJSHead = `
const sleep = ms => new Promise(r => setTimeout(r, ms));
const until = async sel => { for (let i = 0; i < 60 && !document.querySelector(sel); i++) await sleep(100); return document.querySelector(sel); };
const errs = [];
const W = innerWidth;
const rects = el => { const out = []; const w = document.createTreeWalker(el, NodeFilter.SHOW_TEXT); let n; while ((n = w.nextNode())) { if (!n.textContent.trim()) continue; const r = document.createRange(); r.selectNodeContents(n); out.push(...[...r.getClientRects()].filter(x => x.width > 0)); } return out; };
const clipped = el => { const cs = getComputedStyle(el); return cs.overflowX !== 'visible' && el.scrollWidth > el.clientWidth + 1; };
const faces = root => root.querySelectorAll('button, .btn').forEach(b => { const r = b.getBoundingClientRect(); if (r.width && !/Manrope/.test(getComputedStyle(b).fontFamily)) errs.push('a button not in the sans face: ' + (b.textContent.trim() || b.getAttribute('aria-label')).slice(0, 30)); });
`

// the profile list: the table fits its card, and every pill of the last column
// is whole (31 Dec: columns that were gone still had widths, and the pill ran
// past the card at 1280)
const layoutJSProfiles = layoutJSHead + `
await until('.prf-tbl tbody tr td:last-child .b');
const box = document.querySelector('.prf-scroll');
if (box.scrollWidth > box.clientWidth) errs.push('the table is ' + box.scrollWidth + ' px wide in ' + box.clientWidth);
const right = box.getBoundingClientRect().right;
const pills = document.querySelectorAll('.prf-tbl tbody tr td:last-child .b');
if (pills.length < 10) errs.push('only ' + pills.length + ' pills');
pills.forEach(p => { if (p.getBoundingClientRect().right > right || clipped(p)) errs.push('a pill is cut: ' + p.textContent.trim()); });
if (errs.length) throw new Error(errs.join(' | '));
`

// New benchmark: a card that cannot be picked says why across the card's whole
// width, at full contrast (31 Dec: a class name of an older grid rule put the
// reason into a 20 px column, one word per line, and the card's grey over it)
const layoutJSOffCard = layoutJSHead + `
const why = await until('.ed-card-tpl.off [data-why]');
if (!why) throw new Error('no card with a reason');
const card = why.closest('.ed-card-tpl'), cs = getComputedStyle(card);
const inner = card.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight);
const rs = rects(why), wide = Math.max(...rs.map(r => r.right)) - Math.min(...rs.map(r => r.left));
if (wide < inner * 0.6) errs.push('the reason is ' + Math.round(wide) + ' px wide in a card of ' + Math.round(inner));
let seen = 1; for (let e = why; e; e = e.parentElement) seen *= Number(getComputedStyle(e).opacity);
if (seen < 1) errs.push('the reason is dimmed to ' + seen);
if (!(Number(getComputedStyle(card.querySelector('b')).opacity) < 1)) errs.push('the title of a card that cannot be picked is not greyed');
if (errs.length) throw new Error(errs.join(' | '));
`

// The toolbar of the profile list stays on one line while a search names the
// hidden profiles. The fixture has no stored profiles, so the longest words
// the page builds are written into its own elements before the measure.
const layoutJSToolbar = layoutJSHead + `
await until('.prf-bar .prf-count');
const bar = document.querySelector('.prf-bar'), btn = bar.querySelector('button[data-gen]');
if (!btn) throw new Error('no button for the hidden profiles');
btn.firstChild.textContent = 'Show test and stored profiles too';
btn.querySelector('.n').textContent = '88 test · 88 stored';
bar.querySelector('.prf-count').textContent = '188 profiles · 88 test and 88 stored match too';
const kids = [...bar.children].map(e => ({ name: e.textContent.trim().slice(0, 20) || e.className, sx: e.matches('.sx'), r: e.getBoundingClientRect() }));
if (kids.length < 4) errs.push('only ' + kids.length + ' parts in the toolbar');
const mid = kids[0].r.top + kids[0].r.height / 2;
kids.forEach(k => { if (k.r.top > mid || k.r.bottom < mid) errs.push('on another line: ' + k.name);
  if (!k.sx && k.r.height > 30) errs.push('broken over lines: ' + k.name); });
if (kids[0].r.width < 160) errs.push('the search field is only ' + Math.round(kids[0].r.width) + ' px');
if (errs.length) throw new Error(errs.join(' | ') + ' | widths ' + kids.map(k => Math.round(k.r.width)).join(', ') + ' in ' + bar.clientWidth);
`

// The delete dialog of a profile with a long script opens at its top, with the
// keyboard in the comment (the dry run's answer is given here).
const layoutJSDelete = layoutJSHead + `
const real = window.fetch;
const long = { kind: 'script', script: Array.from({ length: 60 }, (_, i) => 'line ' + i).join(String.fromCharCode(10)) };
window.fetch = (u, o) => (o && o.method === 'DELETE' ? Promise.resolve(new Response(JSON.stringify({ changed: true, revision: 1, diff: [{ path: 'profiles.x', old: long }] }), { status: 200, headers: { 'Content-Type': 'application/json' } })) : real(u, o));
(await until('aside.side button[data-act=delete]')).click();
await until('div.dlg textarea'); await sleep(500);
const dlg = document.querySelector('div.dlg');
if (!dlg) throw new Error('no dialog');
if (dlg.scrollHeight <= dlg.clientHeight) errs.push('the dialog is not long enough to scroll: ' + dlg.textContent.slice(0, 80));
if (dlg.scrollTop !== 0) errs.push('the dialog opens scrolled by ' + dlg.scrollTop);
if (!document.activeElement || document.activeElement.tagName !== 'TEXTAREA') errs.push('the comment has no keyboard focus');
if (errs.length) throw new Error(errs.join(' | '));
`

// The part of it that needs no browser: app.css gives a width to every column
// the profile list draws and to no other.
func TestProfileListColumnsCSS(t *testing.T) {
	src := uiText(t, uiNextDir+"views/profiles.js")
	_, head, ok := strings.Cut(src, "h('table.tbl.prf-tbl',")
	head, _, ok2 := strings.Cut(head, "h('tbody'")
	if !ok || !ok2 {
		t.Fatal("views/profiles.js: the profile list's table is not found")
	}
	cols := strings.Count(head, "h('th'")
	sized := map[string]bool{}
	for _, m := range regexp.MustCompile(`\.prf-tbl t[hd]:nth-child\((\d+)\)`).FindAllStringSubmatch(uiText(t, uiNextDir+"app.css"), -1) {
		sized[m[1]] = true
	}
	if cols == 0 || len(sized) != cols {
		t.Errorf("the profile list has %d columns, app.css sizes %d: %v", cols, len(sized), sized)
	}
	for i := 1; i <= cols; i++ {
		if !sized[strconv.Itoa(i)] {
			t.Errorf("app.css has no width for column %d of the profile list", i)
		}
	}
}

// the profile panel: no fact cut, every fact's text inside the panel, every
// button of the foot inside the window
const layoutJSPanel = layoutJSHead + `
await until('aside.side [data-extra-args]');
const side = document.querySelector('aside.side');
if (!side) throw new Error('no panel');
const box = side.getBoundingClientRect();
const dds = side.querySelectorAll('dl.prf-facts dd');
if (dds.length < 5) errs.push('only ' + dds.length + ' facts');
dds.forEach(dd => { [dd, ...dd.querySelectorAll('*')].forEach(el => { if (clipped(el)) errs.push('a fact is cut: ' + el.textContent.trim().slice(0, 40)); });
  rects(dd).forEach(r => { if (r.right > box.right + 1 || r.left < box.left - 1) errs.push('a fact past the panel: ' + dd.textContent.trim().slice(0, 40)); }); });
const acts = side.querySelectorAll('.sf button, .sf a.btn');
if (acts.length < 5) errs.push('only ' + acts.length + ' actions in the foot');
acts.forEach(b => { const r = b.getBoundingClientRect(); if (r.left < -1 || r.right > W + 1 || r.width === 0) errs.push('an action out of the window: ' + b.textContent.trim()); });
faces(side);
if (errs.length) throw new Error(errs.join(' | '));
`

// "Compare with…": any profile picked, every setting shown; the dialog inside
// the window, nothing in it scrolls sideways, no word of a label is broken,
// no "null" or "undefined", the buttons in the sans face
const layoutJSCompare = layoutJSHead + `
await until('aside.side [data-extra-args]');
document.querySelector('aside.side button[data-act=compare]').click();
(await until('div.dlg button[data-pick]')).click();
(await until('div.dlg table.cmp-tbl'));
const sw = document.querySelector('div.dlg button.switch'); if (sw) sw.click();
await sleep(300);
const dlg = document.querySelector('div.dlg');
const box = dlg.getBoundingClientRect();
if (box.left < -1 || box.right > W + 1) errs.push('the dialog is wider than the window');
if (/null|undefined/.test(dlg.textContent)) errs.push('the dialog prints null or undefined');
[dlg, ...dlg.querySelectorAll('*')].forEach(el => { if (clipped(el)) errs.push('scrolls or cuts sideways: ' + el.className + ' ' + el.textContent.trim().slice(0, 30)); });
dlg.querySelectorAll('table.cmp-tbl td').forEach(td => rects(td).forEach(r => { if (r.right > box.right + 1) errs.push('past the dialog: ' + td.textContent.trim().slice(0, 30)); }));
dlg.querySelectorAll('table.cmp-tbl td:first-child').forEach(td => { const w = document.createTreeWalker(td, NodeFilter.SHOW_TEXT); let n;
  while ((n = w.nextNode())) { const re = /\S+/g; let m; while ((m = re.exec(n.textContent))) { const r = document.createRange(); r.setStart(n, m.index); r.setEnd(n, m.index + m[0].length);
    const lines = new Set([...r.getClientRects()].filter(x => x.width > 0).map(x => Math.round(x.top))); if (lines.size > 1) errs.push('a word broken in a label: ' + m[0]); } } });
const rows = dlg.querySelectorAll('table.cmp-tbl tbody tr').length;
if (rows < 5) errs.push('only ' + rows + ' rows');
faces(dlg);
if (errs.length) throw new Error(errs.join(' | '));
`

// the Test profiles list: every button's label in the sans face (Promote sits in a figure cell)
const layoutJSFaces = layoutJSHead + `
await until('tr[data-profile] button[data-act=promote]');
faces(document);
if (errs.length) throw new Error(errs.join(' | '));
`
