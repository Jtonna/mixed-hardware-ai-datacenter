// profilediff.js: "Compare with…" (the owner's walkthrough, build-92 W2).
// Pure functions, no DOM and no fetch: the test-profile panel's compare
// dialog (views/profiles.js compareDialog) reads two profiles
// (GET /api/config/profiles/<id>) and hands their specs here.

// the figures as core/format.js writes them (this module imports nothing:
// node runs it alone in TestUINextProfileDiff)
const nf0 = new Intl.NumberFormat('en-US', { maximumFractionDigits: 0 });
const nf1 = new Intl.NumberFormat('en-US', { minimumFractionDigits: 1, maximumFractionDigits: 1 });
const num = v => nf0.format(v);
const gib = v => (Math.abs(v) < 1023.5 ? nf0.format(Math.round(v)) + ' MiB' : nf1.format(v / 1024) + ' GiB');

const same = (x, y) => JSON.stringify(x === undefined ? null : x) === JSON.stringify(y === undefined ? null : y);

// SETTINGS: THE one table of the settings "Compare with…" knows, in the
// profile panel's words (the reviewer, build-92): label; show(v) -> the
// written value as text; def(spec) -> what an
// unwritten setting means, in words, when it has a default (else "not set");
// dv(spec) -> the default as a value, so a written default and an unwritten
// one are the same; mono: the written value is an id, a file or a figure. A key not in the table is shown as its raw key, in mono.
const list = v => (Array.isArray(v) ? v : v == null ? [] : [v]);
const stageOf = sp => (sp.generated ? 'test' : 'production');
const STAGE = { test: 'Test', production: 'Production' };
export const SETTINGS = {
  kind: { label: 'Kind', show: v => ({ command: 'A program (command)', script: 'A script' }[v] || String(v)) },
  needs_mib: { label: 'Memory need', show: v => `${gib(v)} (${num(v)} MiB)` },
  cmd: { label: 'Command', show: v => list(v).join(' '), mono: true },
  check_endpoint: { label: 'Readiness path', mono: true },
  aliases: { label: 'Aliases', show: v => (list(v).length ? list(v).join(', ') : 'none'), mono: true, def: () => 'none', dv: () => [] },
  description: { label: 'Description' },
  display_name: { label: 'Display name' },
  generated: { label: 'Generated', show: v => (v ? 'yes, for benchmarks' : 'no, made by hand'), def: () => 'no, made by hand', dv: () => false },
  stage: { label: 'Stage', show: v => STAGE[v] || String(v), def: sp => STAGE[stageOf(sp)] + ' (not marked: the rule)', dv: sp => stageOf(sp) },
  ttl: { label: 'Idle time before unload', mono: true, def: () => 'the default' },
  load_timeout: { label: 'Load timeout', mono: true, def: () => 'the default' },
  stall_timeout: { label: 'Stall timeout', mono: true, def: () => 'the default' },
};
// effective(k, v, spec) -> v, or the setting's default when v is not written
const effective = (k, v, spec) => (v === undefined && SETTINGS[k] && SETTINGS[k].dv ? SETTINGS[k].dv(spec || {}) : v);

// profileDiff(a, b, order) -> one row a setting: {key, a, b, same, only}.
// a and b are profile specs (objects); order lists the keys to put first
// (the editor's order), the rest follow by name. A setting written
// on one side only has only: 'a' or 'b' (its value on the other side is
// undefined); written on neither side, it is left out. same: equal values.
// The caller shows the rows with same false, or all of them.
export function profileDiff(a, b, order = []) {
  a = a || {}; b = b || {};
  const keys = [...new Set([...Object.keys(a), ...Object.keys(b)])].filter(k => a[k] !== undefined || b[k] !== undefined);
  const rank = k => { const i = order.indexOf(k); return i < 0 ? order.length : i; };
  keys.sort((x, y) => rank(x) - rank(y) || x.localeCompare(y));
  const row = (key, va, vb, ea = va, eb = vb) => ({ key, a: va, b: vb, same: same(ea, eb), only: va === undefined ? 'b' : vb === undefined ? 'a' : null });
  // a written default and an unwritten setting are the same (generated false and no generated)
  return keys.map(k => row(k, a[k], b[k], effective(k, a[k], a), effective(k, b[k], b)));
}

// describe(r, specA, specB) -> {label, a, b, keyRaw, monoA, monoB}: one row
// of profileDiff in the page's words through SETTINGS. A key SETTINGS does
// not know (a field of a profile kept as stored, for one) keeps its raw key
// (keyRaw: shown in mono) and its raw value.
export function describe(r, specA, specB) {
  const s = SETTINGS[r.key];
  const raw = v => (Array.isArray(v) ? v.join(', ') : v && typeof v === 'object' ? JSON.stringify(v) : String(v));
  const text = (v, sp) => (v === undefined ? (s && s.def ? s.def(sp || {}) : 'not set') : s && s.show ? s.show(v) : raw(v));
  const mono = v => v !== undefined && (!s || !!s.mono);
  return { label: s ? s.label : r.key, keyRaw: !s, a: text(r.a, specA), b: text(r.b, specB), monoA: mono(r.a), monoB: mono(r.b) };
}
