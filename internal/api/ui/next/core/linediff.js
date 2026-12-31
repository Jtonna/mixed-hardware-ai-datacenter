// linediff.js: two texts compared line by line, for core/ui.js diffView.
// Text in, rows out. No DOM and no import, so that a test runs it alone in
// node.

const AROUND = 3; // unchanged lines shown on each side of a change
const MOST = 4e6; // cells of the comparison; a larger changed part is shown as replaced whole

// a line keeps its line break, so a missing one at the end is a difference
const split = t => t.match(/[^\n]*\n|[^\n]+/g) || [];

// ops(a, b) -> [[' ' | '-' | '+', line]]: the fewest removed and added lines
// between the lines a and b (the longest common subsequence); the removed
// lines of a changed place come before the added ones.
function ops(a, b) {
  const n = a.length, m = b.length;
  if (n * m > MOST) return a.map(l => ['-', l]).concat(b.map(l => ['+', l]));
  const w = m + 1, len = new Uint32Array((n + 1) * w);
  for (let i = n - 1; i >= 0; i--) for (let j = m - 1; j >= 0; j--) len[i * w + j] = a[i] === b[j] ? len[(i + 1) * w + j + 1] + 1 : Math.max(len[(i + 1) * w + j], len[i * w + j + 1]);
  const out = [];
  let i = 0, j = 0;
  while (i < n || j < m) {
    if (i < n && j < m && a[i] === b[j]) { out.push([' ', a[i]]); i++; j++; }
    else if (i < n && (j === m || len[(i + 1) * w + j] >= len[i * w + j + 1])) out.push(['-', a[i++]]);
    else out.push(['+', b[j++]]);
  }
  return out;
}

// lineDiff(old, new) -> the rows to show: {kind: ' ' | '-' | '+', line,
// text, note} with line the number in the old text for a removed line, else
// in the new one, and {kind: 'gap', count} for unchanged lines left out. note
// says a difference the text does not show: a line break missing at the end,
// or line breaks of the other kind.
export function lineDiff(before, after) {
  const a = split(before), b = split(after);
  let head = 0, tail = 0;
  while (head < a.length && head < b.length && a[head] === b[head]) head++;
  while (tail < a.length - head && tail < b.length - head && a[a.length - 1 - tail] === b[b.length - 1 - tail]) tail++;
  const all = a.slice(0, head).map(l => [' ', l]).concat(ops(a.slice(head, a.length - tail), b.slice(head, b.length - tail)), a.slice(a.length - tail).map(l => [' ', l]));
  const endDiffers = before.endsWith('\n') !== after.endsWith('\n'), breaksDiffer = before.includes('\r\n') !== after.includes('\r\n');
  let i = 0, j = 0;
  const rows = all.map(([kind, l]) => {
    if (kind !== '+') i++;
    if (kind !== '-') j++;
    const note = kind === ' ' ? '' : endDiffers && !l.endsWith('\n') ? 'no line break at the end' : breaksDiffer && l.endsWith('\r\n') ? 'Windows line break' : '';
    return { kind, line: kind === '-' ? i : j, text: l.replace(/\r?\n$/, ''), note };
  });
  // near[k]: row k is a change or within AROUND rows of one
  const near = new Uint8Array(rows.length);
  rows.forEach((r, k) => { if (r.kind !== ' ') near.fill(1, Math.max(0, k - AROUND), k + AROUND + 1); });
  const out = [];
  for (let k = 0; k < rows.length;) {
    if (near[k]) { out.push(rows[k++]); continue; }
    const from = k;
    while (k < rows.length && !near[k]) k++;
    if (k - from === 1) out.push(rows[from]); // the line itself is as short as saying it is left out
    else out.push({ kind: 'gap', count: k - from });
  }
  return out;
}
