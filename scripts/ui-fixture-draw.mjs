#!/usr/bin/env node
// ui-fixture-draw.mjs: a picture of every state of the script editor, and of
// the two pages that show a changed text by its lines (the review before a
// save, Audit). scripts/gate/pages.mjs draws plain routes; these states need a
// click or typed text, so each is opened by its full address
// (/ui/fx-script-editor.html?state=<state>, scripts/ui-fixture/fx-script-editor.js).
//
// It starts ui-fixture-server.mjs itself on 127.0.0.1 (fixed answers, nothing
// is kept) and stops it at the end: no scheduler is needed or reached.
//
//   node scripts/ui-fixture-draw.mjs [--out DIR] [--widths 1536,1280] [--states a,b] [--list]
//
// It writes <state>-<width>.png, one line per picture with what the page gate
// measures, and exits 1 when a state was not reached or the page threw. The
// browser is the page gate's Playwright (scripts/gate/package.json). In its
// image, from the repository's root:
//
//   docker run --rm --init -v "$PWD:/src" -w /src mcr.microsoft.com/playwright:v1.52.0-noble \
//     sh -c 'npm install --prefix scripts/gate && node scripts/ui-fixture-draw.mjs --out script-editor-pages'
import { spawn } from 'node:child_process';
import { mkdir } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { loadPlaywright, measurePage, squeezeVerdict, overlapFindings } from './gate/pages-lib.mjs';

const STATES = ['opened', 'checked', 'plan3', 'outdated', 'edited', 'error', 'library', 'tool', 'pin', 'options', 'conflict', 'reapply', 'refused', 'review', 'leave',
  'skeleton', 'copy', 'testcopy', 'versions', 'review-all', 'audit', 'audit-all'];

const here = dirname(fileURLToPath(import.meta.url));
const o = { out: 'script-editor-pages', widths: '1536,1280', states: STATES.join(',') };
const args = process.argv.slice(2);
if (args[0] === '--list') { console.log(STATES.join('\n')); process.exit(0); }
for (let i = 0; i < args.length; i += 2) {
  const k = args[i].replace(/^--/, '');
  if (!Object.hasOwn(o, k) || args[i + 1] == null) { console.error('usage: node scripts/ui-fixture-draw.mjs [--out DIR] [--widths 1536,1280] [--states a,b] [--list]'); process.exit(2); }
  o[k] = args[i + 1];
}

const { chromium } = await loadPlaywright();
const port = 20000 + Math.floor(Math.random() * 20000), base = 'http://127.0.0.1:' + port;
const server = spawn(process.execPath, [join(here, 'ui-fixture-server.mjs'), '--host', '127.0.0.1', '--port', String(port), '--catalog', '--scripts'], { stdio: ['ignore', 'ignore', 'inherit'] });
let bad = 0, browser = null;
try {
  for (let i = 0; ; i++) {
    try { await fetch(base + '/ui/'); break; } catch (e) { if (i > 50) throw e; await new Promise(r => setTimeout(r, 200)); }
  }
  await mkdir(o.out, { recursive: true });
  browser = await chromium.launch({ args: ['--font-render-hinting=none', '--disable-lcd-text', '--force-color-profile=srgb', '--disable-gpu'] });
  for (const state of o.states.split(',')) {
    for (const width of o.widths.split(',').map(Number)) {
      const page = await browser.newPage({ viewport: { width, height: 864 }, deviceScaleFactor: 1, colorScheme: 'light', reducedMotion: 'reduce', locale: 'en-US', timezoneId: 'UTC' });
      const thrown = [];
      page.on('pageerror', e => thrown.push(String(e && e.message || e).slice(0, 300)));
      let said = '';
      try {
        await page.goto(`${base}/ui/fx-script-editor.html?state=${state}`, { waitUntil: 'load', timeout: 30000 });
        await page.waitForSelector('html[data-fx=ready]', { state: 'attached', timeout: 20000 });
        await page.evaluate(() => document.fonts.ready.then(() => true));
        await page.waitForTimeout(500);
        const m = await page.evaluate(measurePage, { minChars: 12, verdict: squeezeVerdict.toString(), overlaps: overlapFindings.toString() });
        said = `sideways ${m.sideways ? 1 : 0}, squeezed ${m.squeezed}, overlaps ${m.overlaps}`;
        for (const f of m.overlapSamples) said += `\n  '${f.a}' over '${f.b}'`;
        for (const f of m.samples) said += '\n  squeezed ' + JSON.stringify(f);
      } catch (e) { thrown.push(String(e.message).split('\n')[0]); }
      // a window as high as the page: a dialog's backdrop then covers all of it
      await page.setViewportSize({ width, height: Math.max(864, await page.evaluate(() => document.documentElement.scrollHeight)) });
      await page.waitForTimeout(200);
      await page.screenshot({ path: join(o.out, `${state}-${width}.png`) });
      await page.close();
      if (thrown.length) bad++;
      console.log(`${state}-${width}: ${thrown.length ? 'FAILED ' + thrown.join('; ') : said}`);
    }
  }
} finally {
  if (browser) await browser.close();
  server.kill();
}
process.exit(bad ? 1 : 0);
