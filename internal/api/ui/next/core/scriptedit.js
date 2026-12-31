// scriptedit.js: the script editor's pure parts (views/profiles/script.js):
// text and values in, text and values out. No DOM and no import, so that a
// test runs it alone in node.

// skeleton(engine) -> the text a new script profile starts with: one role,
// the same for every engine, to be completed at the TODO lines.
export const skeleton = engine => `# plan() says what a load of this profile starts, where, and what it needs.
# Complete the TODO lines, then press Check.

def plan(req, fleet):
    e = engine("${engine || 'TODO'}")

    # TODO: what the program needs on its zone, in MiB
    need = mem(device_mib = 8192, ram_mib = 1024)

    nodes = fleet.nodes(can_run = e, fits = need)
    if not nodes:
        fleet.wait("no zone has room for %d MiB" % need.device_mib)

    serve = role(
        nodes[0], e,
        # TODO: a program of the build (leave it out for a container engine)
        program = "TODO",
        # TODO: its arguments; BIND and PORT are filled in at the start
        args = ["--host", BIND, "--port", PORT],
        needs = need,
    )

    # TODO: api is "chat", "images" or "audio"; health is a path that answers once it is ready
    return plan([serve], api = "chat", health = "/health", ready_timeout_s = 300)
`;

// placeOf("profile.star:3:5") -> {line: 3, file: ''}: a place in the
// profile's own text. A place in an engine's library has that library's
// file name (its load() name) as file; null when there is no place.
export function placeOf(pos) {
  const m = /^(.*?):(\d+)(?::\d+)?$/.exec(String(pos || ''));
  return m ? { line: Number(m[2]), file: m[1] === 'profile.star' ? '' : m[1] } : null;
}

// lineSpan(text, line) -> [start, end] of a line (1 is the first), without
// its line break; a line past the end is the last one.
export function lineSpan(text, line) {
  let start = 0;
  for (let n = 1; n < line; n++) {
    const i = text.indexOf('\n', start);
    if (i < 0) break;
    start = i + 1;
  }
  const end = text.indexOf('\n', start);
  return [start, end < 0 ? text.length : end];
}

// indentAt(text, at) -> the spaces and tabs the line of position at starts
// with, as far as at: what Enter puts on the next line.
export function indentAt(text, at) {
  const start = text.lastIndexOf('\n', at - 1) + 1;
  return /^[ \t]*/.exec(text.slice(start, at))[0];
}

export const lineCount = text => text.split('\n').length;

// The options as rows {name, type, text}: type text, number or yesno, so
// that 30 and "30" stay what they are.
const typeOf = v => (typeof v === 'number' ? 'number' : typeof v === 'boolean' ? 'yesno' : 'text');
export const optionRows = options => Object.entries(options || {}).map(([name, v]) => ({ name, type: typeOf(v), text: String(v) }));

// optionValues(rows) -> {options, errors}: errors has one text a row, ''
// for a good one; options is undefined when there is no row.
export function optionValues(rows) {
  const seen = new Set();
  const errors = [], out = [];
  for (const r of rows) {
    const name = r.name.trim();
    let v = r.text, err = '';
    if (r.type === 'number') { v = Number(r.text); if (!r.text.trim() || !Number.isFinite(v)) err = 'Enter a number.'; }
    if (r.type === 'yesno') v = r.text === 'true';
    if (!name) err = 'An option needs a name.';
    else if (seen.has(name)) err = `The name ${name} is used twice.`;
    seen.add(name);
    errors.push(err);
    out.push([name, v]);
  }
  return { options: out.length ? Object.fromEntries(out) : undefined, errors };
}

// scriptVersions(entries) -> the audit entries that changed the script, as
// they came (newest first): [{id, revision, ts, actor, source, comment, script}]
export const scriptVersions = entries => (entries || []).filter(e => e.after && typeof e.after.script === 'string' && !(e.before && e.before.script === e.after.script))
  .map(e => ({ id: e.id, revision: e.revision, ts: e.ts, actor: e.actor, source: e.source, comment: e.comment, script: e.after.script }));
