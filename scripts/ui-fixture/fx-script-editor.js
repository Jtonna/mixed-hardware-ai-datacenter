// fx-script-editor.js: the script editor in the states that need a click or
// typed text, for a picture. Served at /ui/fx-script-editor.html?state=<state>
// with --scripts; the state picks the route itself:
//   opened      a script profile as opened (production, a copy loaded)
//   checked     the plan after Check          plan3     a plan on three zones
//   outdated    edited after a check          edited    unsaved edits, nothing checked
//   error       a script error with its line, the line selected
//   library     an error in a library's file  tool      "needs a tool run"
//   pin         a pinned build the store does not hold
//   options     an option name used twice
//   conflict    the save meets a newer revision (needs PUT let through)
//   review      the review of a save of an unchecked text (needs PUT)
//   leave       leaving with unsaved edits
//   skeleton    a new script profile          copy      a copy of a script profile
//   testcopy    "Save as a test copy" of an edited production profile
//   versions    the earlier versions
//   review-all  the review with "Show all" open
//   audit       the Audit page, a changed script open  audit-all   its "Show all" open
// scripts/ui-fixture-draw.mjs draws them all.
const state = new URLSearchParams(location.search).get('state') || 'opened';
const wait = (f, ms = 8000) => new Promise((ok, no) => {
  const t0 = Date.now();
  const tick = () => { const v = f(); if (v) ok(v); else if (Date.now() - t0 > ms) no(new Error('fx-script-editor: timed out in ' + state)); else setTimeout(tick, 50); };
  tick();
});
const $ = s => document.querySelector(s);
const press = async s => (await wait(() => $(s))).click();
const type = async (s, text) => { const e = await wait(() => $(s)); e.value = text(e.value); e.dispatchEvent(new Event('input', { bubbles: true })); };
const edit = () => type('.sed-text', v => v.replace('--sampler", "euler"', '--sampler", "dpm"').replace('int(size) > 32768', 'int(size) > 16384'));
const check = async () => { await press('[data-check]'); await wait(() => $('[data-result]')); };
const ROUTE = { error: 'broken-script', library: 'library-error', tool: 'needs-tool', pin: 'old-pin', plan3: 'big-chat', conflict: 'shared-edit', skeleton: 'new?kind=script', copy: 'new?from=image-maker' };
const DO = {
  checked: check, plan3: check, library: check, tool: check, pin: check,
  error: async () => { await check(); await press('.sed-line'); },
  outdated: async () => { await check(); await edit(); },
  edited: edit,
  options: async () => { await press('[data-add-option]'); await type('.sed-opt[data-i="3"] input', () => 'steps'); },
  conflict: async () => { await edit(); await press('[data-save]'); await wait(() => /changed the configuration first/.test(document.body.textContent)); },
  review: async () => { await edit(); await type('.sed-opt[data-opt=steps] input[aria-label=Value]', () => '40'); await press('[data-save]'); await wait(() => $('.diff')); },
  'review-all': async () => { await DO.review(); await press('.dl-all summary'); },
  audit: async () => { await press('.ev a[aria-expanded=false]'); await wait(() => $('.dl')); },
  'audit-all': async () => { await DO.audit(); await press('.dl-all summary'); },
  leave: async () => { await edit(); location.hash = '#/profiles'; await wait(() => $('[data-dlg=ask]')); },
  testcopy: async () => { await edit(); await press('[data-copy]'); await wait(() => $('input[data-pname]')); },
  versions: async () => { await press('[data-versions]'); await wait(() => $('.sed-ver')); },
};
(async () => {
  const audit = state.startsWith('audit');
  location.hash = audit ? '#/audit?target=image-maker' : '#/profiles/' + (ROUTE[state] || 'image-maker');
  await wait(() => (audit ? $('.ev') : $('.sed-text') && $('.sed-pin')));
  if (DO[state]) await DO[state]();
  if (state !== 'error' && document.activeElement && document.activeElement.blur) document.activeElement.blur();
  document.documentElement.dataset.fx = 'ready';
})();
