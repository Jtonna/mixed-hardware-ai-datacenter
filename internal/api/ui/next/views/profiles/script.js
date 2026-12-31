// views/profiles/script.js: the editor of a script profile (kind: script),
// on the Profiles page (#/profiles/<id>, #/profiles/new?kind=script and
// ?from=<script profile>): the script in a plain text box with line numbers,
// its options, the engine builds it pins, and the few other fields such a
// profile has. "Check" asks the server what the text on the page would do
// (POST /api/config/check-profile: it saves and starts nothing); Save goes
// through the review every profile save uses (views/profiles.js saveProfile).
//
// Reads: GET /api/engines (builds, the active one, tags) and, on request,
// GET /api/audit?section=profiles&target=<id> (earlier versions).

import { h } from '../../core/dom.js';
import { state } from '../../core/store.js';
import * as api from '../../core/api.js';
import { setLeaveGuard } from '../../core/router.js';
import { badge, banner, button, dialog, schemaForm } from '../../core/ui.js';
import { gib, mib, ago, num, plural } from '../../core/format.js';
import { clone, fieldOfMessage, sourceBadge } from '../../core/configdata.js';
import { skeleton, placeOf, lineSpan, indentAt, lineCount, optionRows, optionValues, scriptVersions } from '../../core/scriptedit.js';

// the fields a script profile has beside its script, options and builds
const OTHER = ['display_name', 'description', 'aliases', 'ttl', 'stall_timeout'];
const LABELS = { display_name: 'Display name', description: 'Description', aliases: 'Aliases', ttl: 'Idle time before unload', stall_timeout: 'Stall timeout' };
const PLACEHOLDER = { display_name: 'Shown in place of the id; leave empty to show the id', ttl: 'Same as the ttl setting', stall_timeout: 'Same as the stall_timeout setting' };

const NOTES = ['A queued request takes the new script at once; a loaded copy keeps its script until its next load.',
  'A rollback restores the whole configuration, not this profile alone.'];

// what a load would do now (plan.action of the check)
const ACTIONS = {
  start: ['Would start now', 'ready'], evict: ['Would make room first', 'q'], queue: ['Would wait', 'n'], wait: ['Would wait', 'n'],
  backoff: ['Held back', 'aside'], reject: ['Would be refused', 'fail'],
};
const needsTool = text => /needs a tool run/.test(text || '');
const lines = text => String(text).replace(/\r\n?/g, '\n'); // as a text box gives its value

export const stageOf = p => p.stage || (p.generated ? 'test' : 'production');

const ask = (title, text, yes) => dialog({ title, body: h('p', { 'data-dlg': 'ask' }, text),
  actions: [{ label: 'Stay', value: false, autofocus: true }, { label: yes, kind: 'dng', value: true }] }).then(v => v === true);

// makeScriptEditor(o) -> {el, redraw(), close()}
//   mode     'edit', 'new' (from the skeleton) or 'dup' (a copy of o.from)
//   id       the profile (edit)       initial   its spec, or the copy's
//   newId    the name offered         revision  the configuration it was read at
//   fields   the schema's profile fields        exists(name)  is it taken
//   edited   the copy already holds unsaved edits
//   back     the list's address
//   onSave(id, profile, {revision, note, setMessages})
//   onCopy(profile)  "Save as a test copy": the page's text in a new profile
export function makeScriptEditor(o) {
  const { mode } = o;
  const isNew = mode !== 'edit';
  const orig = Object.assign(clone(o.initial || {}), { kind: 'script' });
  if (isNew) orig.stage = 'test';
  const stage = stageOf(orig);
  let stored = typeof orig.script === 'string' ? orig.script : skeleton('');
  let engines = null, enginesErr = '';
  const pins = Object.assign({}, orig.engines);
  let opts = optionRows(orig.options);

  // ---- the name of a new one ----
  const idInput = h('input', { class: 'input mono', type: 'text', value: o.newId || '', placeholder: 'for example my-model-test', autocomplete: 'off', spellcheck: 'false', 'aria-label': 'Profile name', 'data-pname': '' });
  const idErr = h('span.err', { role: 'alert' });
  idInput.addEventListener('input', () => { idErr.textContent = ''; idInput.setAttribute('aria-invalid', 'false'); changed(); });

  // ---- the script ----
  const ta = h('textarea', { class: 'sed-text', wrap: 'off', spellcheck: 'false', autocapitalize: 'off', autocomplete: 'off', 'aria-label': 'Script', rows: 26 });
  ta.value = lines(stored);
  // the numbers are moved with the text. The browser sends no scroll event when
  // the text shrinks and is back at the same place within one frame, so
  // number() reads the place again on the next frame
  const nums = h('div'), gutter = h('div.sed-gutter', { 'aria-hidden': 'true' }, nums);
  const follow = () => { nums.style.transform = 'translateY(' + -ta.scrollTop + 'px)'; };
  let numbered = 0;
  function number() {
    const n = lineCount(ta.value);
    while (numbered < n) nums.appendChild(h('div', String(++numbered)));
    while (numbered > n) { nums.lastChild.remove(); numbered--; }
    follow();
    requestAnimationFrame(follow);
  }
  ta.addEventListener('scroll', follow);
  ta.addEventListener('input', () => { number(); changed(); });
  ta.addEventListener('keydown', e => {
    if (e.key !== 'Enter' || e.isComposing || e.ctrlKey || e.metaKey || e.altKey) return;
    const from = ta.selectionStart, indent = indentAt(ta.value, from);
    if (!indent) return; // nothing to keep: the browser's own Enter
    e.preventDefault();
    // insertText keeps the browser's undo; a browser without it gets the text set
    if (document.execCommand && document.execCommand('insertText', false, '\n' + indent)) return;
    ta.value = ta.value.slice(0, from) + '\n' + indent + ta.value.slice(ta.selectionEnd);
    ta.setSelectionRange(from + 1 + indent.length, from + 1 + indent.length);
    number(); changed();
  });
  // the text as it goes to the server: untouched, exactly as it was stored
  const scriptText = () => (ta.value === lines(stored) ? stored : ta.value);
  function putScript(text) { ta.value = lines(text); number(); changed(); }
  function selectLine(n) {
    const [a, b] = lineSpan(ta.value, n);
    ta.focus();
    ta.setSelectionRange(a, b);
    ta.scrollTop = Math.max(0, (n - 6) * (ta.scrollHeight / Math.max(1, lineCount(ta.value))));
    ta.scrollLeft = 0;
    follow();
    ta.scrollIntoView({ block: 'nearest' });
  }
  const lineLink = n => h('button.sed-line', { type: 'button', 'data-line': String(n), title: 'Select this line', onclick: () => selectLine(n) }, 'line ' + n);

  // ---- the options ----
  const optBox = h('div.col', { style: 'gap:8px' });
  let optErrs = [];
  function drawOptions() {
    optErrs = [];
    optBox.replaceChildren(
      opts.length ? h('div.sed-opts', { role: 'group', 'aria-label': 'Options' }, opts.map((r, i) => {
        const err = h('span.err', { role: 'alert' });
        optErrs.push(err);
        const value = r.type === 'yesno'
          ? h('select.select', { 'aria-label': 'Value', onchange: e => { r.text = e.target.value; edited(); } }, [['true', 'yes'], ['false', 'no']].map(([v, t]) => h('option', { value: v, selected: (r.text === 'true') === (v === 'true') }, t)))
          : h('input.input.mono', { type: 'text', value: r.text, 'aria-label': 'Value', autocomplete: 'off', spellcheck: 'false', inputmode: r.type === 'number' ? 'decimal' : null });
        if (r.type !== 'yesno') value.addEventListener('input', () => { r.text = value.value; edited(); });
        const name = h('input.input.mono', { type: 'text', value: r.name, 'aria-label': 'Option name', 'data-oname': '', placeholder: 'name', autocomplete: 'off', spellcheck: 'false' });
        name.addEventListener('input', () => { r.name = name.value; edited(); });
        return h('div.sed-opt', { 'data-opt': r.name, 'data-i': String(i) }, name, value,
          h('select.select', { 'aria-label': 'Type', onchange: e => {
            r.type = e.target.value;
            if (r.type === 'yesno') r.text = /^(true|yes|1)$/i.test(r.text.trim()) ? 'true' : 'false';
            drawOptions(); edited(); focusOption(i, 'select[aria-label=Type]');
          } }, [['text', 'text'], ['number', 'number'], ['yesno', 'yes/no']].map(([v, t]) => h('option', { value: v, selected: r.type === v }, t))),
          button('Remove', () => { opts.splice(i, 1); drawOptions(); edited(); focusOption(Math.min(i, opts.length - 1), 'button[data-remove]'); }, 'sm', { 'data-remove': '', 'aria-label': 'Remove option ' + r.name }), err);
      })) : h('p.mut', 'No options. The script reads them as req.options["name"].'),
      h('div', button('Add an option', () => {
        opts.push({ name: '', type: 'text', text: '' }); drawOptions(); edited();
        const all = optBox.querySelectorAll('input[data-oname]'); if (all.length) all[all.length - 1].focus();
      }, 'sm', { 'data-add-option': '' })));
    showOptErrs();
  }
  // a redraw replaces the control in use: the keyboard goes on from the new one,
  // or from "Add an option" when no option is left
  function focusOption(i, control) {
    const x = optBox.querySelector(i < 0 ? 'button[data-add-option]' : `div.sed-opt[data-i="${i}"] ${control}`);
    if (x) x.focus();
  }
  function showOptErrs() { optionValues(opts).errors.forEach((e, i) => { if (optErrs[i]) optErrs[i].textContent = e; }); }
  const edited = () => { showOptErrs(); changed(); };

  // ---- the engine builds ----
  const pinBox = h('div.sed-pins');
  function drawPins() {
    if (!engines && !enginesErr) { pinBox.replaceChildren(h('p.mut', 'Reading the engine builds…')); return; }
    const known = new Map((engines || []).map(e => [e.engine, e]));
    const names = [...new Set([...known.keys(), ...Object.keys(pins), ...Object.keys(orig.engines || {})])].sort();
    pinBox.replaceChildren(
      enginesErr ? banner('warn', ['The engine builds could not be read: ', enginesErr, ' The pins stay as they are.']) : '',
      names.length ? '' : h('p.mut', 'The engine store is empty.'),
      ...names.map(name => {
        const e = known.get(name), pin = pins[name] || '';
        const builds = (e && e.builds) || [];
        const missing = pin && !enginesErr && !builds.some(b => b.build === pin);
        const words = b => [b.build, b.active || b.build === e.active ? 'active' : null, (b.tags || []).join(', ') || null].filter(Boolean).join(' · ');
        return h('div.sed-pin', { 'data-engine': name },
          h('label.mono', { for: 'pin-' + name }, name),
          h('select.select', { id: 'pin-' + name, onchange: ev => { if (ev.target.value) pins[name] = ev.target.value; else delete pins[name]; drawPins(); changed(); const s = pinBox.querySelectorAll('select')[names.indexOf(name)]; if (s) s.focus(); } },
            h('option', { value: '', selected: !pin }, 'Not pinned: follows the active build' + (e && e.active ? ' (' + e.active + ')' : '')),
            pin && !builds.some(b => b.build === pin) ? h('option', { value: pin, selected: true }, pin + (missing ? ' · missing' : '')) : null,
            builds.map(b => h('option', { value: b.build, selected: pin === b.build }, words(b)))),
          missing ? h('span.err', { 'data-missing': '' }, `The store has no build ${pin} of ${name}: a load fails until it is imported or another build is picked.`) : null);
      }));
  }

  // ---- the other fields ----
  const fields = OTHER.map(k => (o.fields || []).find(f => f.key === k)).filter(Boolean);
  const form = schemaForm({ fields: fields.map(f => Object.assign({}, f, { label: LABELS[f.key], placeholder: PLACEHOLDER[f.key] })), values: orig, showDefaults: false, onChange: () => changed() });

  // profile() -> the whole profile as a save sends it. A write replaces the
  // stored profile, so everything this page does not draw goes back as it was read.
  function profile() {
    const out = clone(orig);
    const put = (k, v) => { if (v === undefined || v === null || v === '' || (Array.isArray(v) && !v.length) || (typeof v === 'object' && !Object.keys(v).length)) delete out[k]; else out[k] = v; };
    out.script = scriptText();
    put('options', optionValues(opts).options);
    put('engines', Object.assign({}, pins));
    const v = form.values();
    for (const f of fields) put(f.key, v[f.key]);
    return out;
  }
  // valid() -> true when everything on the page can be sent; else the errors stand in place
  function valid(needName) {
    let ok = form.validate();
    showOptErrs();
    if (optionValues(opts).errors.some(Boolean)) ok = false;
    if (needName && isNew) {
      const v = idInput.value.trim();
      const msg = !v ? 'A profile needs a name.' : /\s/.test(v) ? 'A name cannot contain spaces.' : o.exists(v) ? `A profile named ${v} already exists.` : '';
      idErr.textContent = msg;
      idInput.setAttribute('aria-invalid', msg ? 'true' : 'false');
      if (msg) ok = false;
    }
    return ok;
  }

  // ---- unsaved edits ----
  const snap = () => JSON.stringify([isNew ? idInput.value : '', profile(), opts]);
  let base = '';
  const dirty = () => !!o.edited || snap() !== base;
  const name = () => (isNew ? idInput.value.trim() || 'the new profile' : o.id);
  const guard = () => setLeaveGuard(!closed && dirty() ? () => ask('Leave without saving?', `Your changes to ${name()} are not saved.`, 'Leave') : null);
  let closed = false;
  function changed() { drawHead(); drawCheck(); drawFoot(); guard(); }

  // ---- the check ----
  let check = null, checking = false; // check: {of: the text it was run on, res} or {of, error}
  const checkBox = h('div.sed-check', { 'aria-live': 'polite' });
  const textOf = () => JSON.stringify(profile());
  const current = () => !!check && check.of === textOf();
  async function runCheck() {
    if (checking) return;
    if (!valid(false)) { focusBad(); return; }
    const prof = profile(), of = JSON.stringify(prof);
    checking = true; drawCheck();
    try { check = { of, res: await api.post('/api/config/check-profile', { id: isNew ? idInput.value.trim() || 'new-profile' : o.id, profile: prof }) }; } catch (e) { check = { of, error: e.message }; }
    checking = false;
    if (closed) return;
    setMessages((check.res && check.res.messages) || [], true);
    drawCheck(); drawFoot();
    checkBox.scrollIntoView({ block: 'nearest' });
  }
  const checkBtn = button('Check', runCheck, 'lg', { 'data-check': '' });
  function drawCheck() {
    checkBtn.disabled = checking;
    checkBtn.textContent = checking ? 'Checking…' : 'Check';
    checkBox.replaceChildren(...[].concat(
      !check ? h('p.mut', 'Not checked yet. Check runs the script against the zones as they are now; it saves nothing and starts nothing.')
        : [current() ? '' : banner('warn', h('span', { 'data-stale': '' }, 'You edited the page after this check: the result is out of date.')), result(check)]));
  }
  function result(c) {
    const cls = 'div.sed-res' + (current() ? '' : '.old');
    if (c.error) return h(cls, banner('err', ['The check could not run: ', c.error]));
    const r = c.res || {}, plan = r.plan;
    const err = plan && plan.script && plan.script.error;
    if (err || (plan && needsTool(plan.reason))) {
      const at = err && placeOf(err.pos), text = err ? err.message : plan.reason;
      if (needsTool(text)) return h(cls, { 'data-result': 'tool' }, banner('info', h('span', h('b', 'Needs a tool run. '), text)));
      return h(cls, { 'data-result': 'error' }, banner('err', h('span', h('b', 'The script fails'),
        !at ? ': ' : at.file ? [' in the library ', h('span.mono', at.file), `, line ${at.line}: `] : [' at ', lineLink(at.line), ': '],
        h('span.sed-msg', text))));
    }
    if (!plan) return h(cls, { 'data-result': 'refused' }, h('p', (r.messages || []).length ? 'A save would be refused: see the message above.' : 'Nothing to show.'));
    const [label, kind] = ACTIONS[plan.action] || [plan.action, 'n'];
    const sc = plan.script || {}, roles = sc.roles || [];
    const victims = (plan.victims || []).map(v => v.profile);
    const free = v => (v == null ? '' : v < 0 ? 'free: not known' : 'of ' + gib(v) + ' free');
    return h(cls, { 'data-result': 'plan' },
      h('p.sed-verdict', badge(label, kind), victims.length ? ' It would unload ' + victims.join(', ') + '.' : null, plan.reason ? ' ' + plan.reason : null),
      plan.instance ? h('p.mut', `A copy is loaded now (${plan.instance}); it keeps its own script. The check runs the text on this page.`) : null,
      roles.length ? h('div.sed-scroll', h('table.tbl.sed-roles',
        h('thead', h('tr', ['Role', 'Zone', 'Program'].map(t => h('th', { scope: 'col' }, t)), h('th.r', { scope: 'col' }, 'Device memory'), h('th.r', { scope: 'col' }, 'RAM'), h('th', { scope: 'col' }, 'Fits'))),
        h('tbody', roles.map(x => h('tr', { 'data-role': x.name },
          h('td', x.name || '–', x.serves && roles.length > 1 ? h('span.sub', 'takes the requests') : null),
          h('td', x.node_name || x.node),
          h('td', h('span.mono', x.program || x.image || '–'), h('span.sub', `${x.engine} ${x.build}`)),
          h('td.r', h('span.mono', { title: mib(x.device_mib) }, gib(x.device_mib)), h('span.sub', free(x.free_device_mib))),
          h('td.r', h('span.mono', { title: mib(x.ram_mib) }, gib(x.ram_mib)), h('span.sub', free(x.free_ram_mib))),
          h('td', x.fits ? 'Yes' : h('span.err-t', x.why || 'No'))))))) : null,
      h('p.mut', Object.keys(sc.engines || {}).length ? ['Pinned: ', h('span.mono', Object.entries(sc.engines).map(([k, v]) => k + ' ' + v).join(', ')), '. '] : 'No build is pinned. ',
        sc.run_ms != null ? `The script ran for ${num(sc.run_ms)} ms. ` : null, `Checked against revision ${num(r.revision)}; the zones can change a moment later.`));
  }

  // ---- what the server refused ----
  const serverBox = h('div');
  function setMessages(messages, ofCheck) {
    const left = [], byKey = Object.fromEntries(fields.map(f => [f.key, '']));
    for (const m of messages || []) {
      const k = fieldOfMessage(m, fields.map(f => f.key).concat(['script', 'options', 'engines']));
      if (k && byKey[k] !== undefined) byKey[k] = (byKey[k] ? byKey[k] + ' ' : '') + m.replace(/^profile "[^"]*":\s*/, '').replace(new RegExp('^' + k + ':\\s*'), '');
      else left.push(m);
    }
    form.setErrors(byKey);
    // the check draws a script's own error itself, with its line
    const own = ofCheck && check && check.res && check.res.plan && check.res.plan.script && check.res.plan.script.error;
    const show = own ? left.filter(m => !m.includes(own.message)) : left;
    const at = m => { const x = /profile\.star:(\d+)/.exec(m); return x ? [' ', lineLink(Number(x[1]))] : null; };
    serverBox.replaceChildren(...(show.length ? [banner('err', h('span', h('b', 'The server does not accept this profile. '), h('ul', { style: 'margin:6px 0 0;padding-left:18px' }, show.map(m => h('li', m, at(m))))))] : []));
  }

  // ---- earlier versions ----
  const histBox = h('div');
  let versions = null, histOpen = false, histErr = '';
  async function toggleHistory() {
    histOpen = !histOpen; drawHistory();
    if (!histOpen) return;
    try { versions = scriptVersions((await api.get('/api/audit', { section: 'profiles', target: o.id, limit: 200 })).entries); histErr = ''; } catch (e) { histErr = e.message; }
    if (!closed) drawHistory();
  }
  const histBtn = isNew ? null : button('Earlier versions', toggleHistory, 'sm', { 'data-versions': '', 'aria-expanded': 'false' });
  function drawHistory() {
    if (histBtn) histBtn.setAttribute('aria-expanded', histOpen ? 'true' : 'false');
    if (!histOpen) { histBox.replaceChildren(); return; }
    histBox.replaceChildren(h('div.sed-hist', { 'data-history': '' },
      h('p.mut', 'The saves that changed this script, as far back as the audit log goes. Picking one puts its script into the box above, to check and save as a new revision; options and engine builds stay as they are on the page.'),
      histErr ? h('p.err-t', 'The audit log could not be read: ' + histErr) : !versions ? h('p.mut', 'Reading…') : !versions.length ? h('p.mut', 'No earlier version is in the audit log.')
        : versions.map(v => h('div.sed-ver', { 'data-rev': String(v.revision) },
          h('span.mono', 'Revision ' + v.revision), sourceBadge(v.source), h('span', v.actor || 'anonymous'), h('span.mut', ago(v.ts)),
          h('span.sed-why', v.comment ? '“' + v.comment + '”' : ''),
          lines(v.script) === ta.value ? h('span.mut', 'in the box now') : button('Put into the editor', async () => {
            if (ta.value !== lines(stored) && !await ask('Replace the script on this page?', 'Your unsaved changes to the script are lost.', 'Replace')) return;
            putScript(v.script); drawHistory();
          }, 'sm', { 'data-put': '' })))));
  }

  // ---- save ----
  function focusBad() {
    const bad = el.querySelector('[aria-invalid=true]') || (optErrs.find(e => e.textContent) || { parentNode: null }).parentNode;
    if (!bad) return;
    const f = bad.matches('input') ? bad : bad.querySelector('input');
    if (f) f.focus();
  }
  function save() {
    if (!valid(true)) { focusBad(); return; }
    const c = current() && check.res;
    const bad = c && ((c.messages || []).length || !c.plan || c.plan.action === 'reject' || (c.plan.script && c.plan.script.error));
    const note = !c ? 'This text was not checked: press Check first to see what it would do.' : bad ? 'The last check of this text did not end in a plan that can run.' : '';
    o.onSave(isNew ? idInput.value.trim() : o.id, profile(), { revision: o.revision, note, setMessages: m => setMessages(m) });
  }
  const saveBtn = button('Save', save, 'lg pri', { 'data-save': '' });
  const copyBtn = !isNew && stage === 'production' ? button('Save as a test copy', () => {
    if (!valid(false)) { focusBad(); return; }
    const p = profile();
    close(); o.onCopy(p);
  }, 'lg', { 'data-copy': '', title: 'Puts the text of this page into a new profile at stage test' }) : null;
  const footState = h('span.mut');
  function drawFoot() {
    footState.textContent = checking ? 'Checking…' : current() ? (check.res && check.res.plan && !(check.res.plan.script && check.res.plan.script.error) ? 'Checked as it is now.' : 'The check did not give a plan.') : 'Not checked as it is now.';
  }

  // ---- the header ----
  const headState = h('div.sed-state');
  function drawHead() {
    const inst = isNew ? null : ((state.status && state.status.instances) || []).find(i => i.profile === o.id);
    headState.replaceChildren(
      badge(stage === 'test' ? 'Test' : 'Production', stage === 'test' ? 'n' : 'use', isNew ? 'A new profile starts at stage test; promote it when it works' : null),
      isNew ? '' : inst ? badge('Loaded', 'ready', 'A copy runs now with the script it was loaded with') : badge('Not loaded', 'n'),
      dirty() ? badge('Unsaved edits', 'q') : '',
      h('span.mut', isNew ? '' : 'read at revision ' + num(o.revision)));
  }

  // ---- a new one: the engine the skeleton names ----
  const engineBox = h('div');
  function drawEnginePick() {
    if (mode !== 'new') return;
    const names = (engines || []).map(e => e.engine);
    const pick = v => { if (ta.value !== lines(stored)) return; stored = skeleton(v); orig.script = stored; ta.value = stored; number(); };
    if (!names.length) { engineBox.replaceChildren(); return; }
    const sel = h('select.select', { 'aria-label': 'Engine', onchange: () => { const was = dirty(); pick(sel.value); if (!was) base = snap(); changed(); } }, names.map(n => h('option', { value: n }, n)));
    if (ta.value === lines(stored)) { const was = dirty(); pick(names[0]); if (!was) base = snap(); }
    engineBox.replaceChildren(h('div.field', { style: 'max-width:460px' }, h('label', 'Engine'), sel, h('span.help', 'Written into the skeleton below, until you edit the script.')));
  }

  const sec = (title, tools, ...body) => h('section.prf-esec', h('div.sed-h', h('h3', title), tools), body);
  const el = h('section', { class: 'panel prf-editor sed', 'data-keep': '', key: 'script-' + (isNew ? mode : o.id) + '-' + Math.random().toString(36).slice(2, 7), 'aria-label': isNew ? 'New script profile' : 'Edit ' + o.id },
    h('div.prf-ebar', h('h2', mode === 'edit' ? ['Script profile ', h('span.mono', o.id)] : mode === 'dup' ? ['New script profile, copied from ', h('span.mono', o.from)] : 'New script profile'),
      headState, h('a.btn.sm', { href: o.back }, 'Back to the list')),
    h('div.prf-ebody',
      serverBox,
      isNew ? h('div.field', { style: 'max-width:460px' }, h('label', 'Name', h('span', { class: 'b b-n' }, 'Required')), idInput,
        h('span.help', 'The model name clients send. It cannot be changed later; to rename, copy the profile and delete the old one.'), idErr) : null,
      engineBox,
      sec('Script', histBtn, h('div.sed-box', gutter, ta), h('div.sed-run', checkBtn, h('span.mut', 'Starlark: def plan(req, fleet) returns what to start and where.')), checkBox, histBox),
      sec('Options', null, optBox),
      sec('Engine builds', null, pinBox),
      sec('Other', null, form.el)),
    h('div.prf-efoot.sed-foot', h('div.sed-notes', NOTES.map(t => h('p', t))),
      h('div.sed-acts', footState, h('a.btn.lg', { href: o.back }, 'Cancel'), copyBtn, saveBtn)));

  function close() { closed = true; setLeaveGuard(null); }

  number(); drawOptions(); drawPins();
  base = snap();
  changed();
  api.get('/api/engines').then(r => { engines = r.engines || []; }, e => { enginesErr = e.message; }).then(() => {
    if (closed) return;
    drawPins(); drawEnginePick(); drawHead();
  });
  return { el, close, redraw: drawHead };
}
