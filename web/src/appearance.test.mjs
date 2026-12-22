import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import path from 'node:path';
import { after, before, test } from 'node:test';
import { startApp } from './testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const LIGHT = 'rgb(255, 255, 255)';
const DARK = 'rgb(26, 26, 27)';

for (const { name, device, saved, expected } of [
  { name: 'a first visit on a dark device', device: 'dark', expected: DARK },
  { name: 'a first visit on a light device', device: 'light', expected: LIGHT },
  { name: 'a saved dark theme on a light device', device: 'light', saved: 'dark', expected: DARK },
  { name: 'a saved light theme on a dark device', device: 'dark', saved: 'light', expected: LIGHT },
]) {
  test(`${name} has its colours before the app's code arrives`, async () => {
    let release;
    const held = new Promise((resolve) => { release = resolve; });
    const page = await app.open('/login', {
      colorScheme: device,
      storage: saved ? { cc_theme: saved } : {},
      waitUntil: 'commit',
      prepare: (p) => p.route('**/assets/*.js', async (route) => { await held; await route.continue(); }),
    });
    await page.waitForFunction(() => performance.getEntriesByName('first-paint').length > 0
      || getComputedStyle(document.body).margin === '0px');
    const look = () => page.evaluate(() => ({
      canvas: getComputedStyle(document.body).backgroundColor,
      scheme: getComputedStyle(document.documentElement).colorScheme,
      started: document.getElementById('root').childElementCount > 0,
    }));
    const scheme = expected === DARK ? 'dark' : 'light';
    assert.deepEqual(await look(), { canvas: expected, scheme, started: false });
    release();
    await page.waitForSelector('#root > *');
    assert.deepEqual(await look(), { canvas: expected, scheme, started: true });
    await page.context().close();
  });
}

test('the built CSS has no highly saturated colour', () => {
  const assets = path.join(app.outDir, 'assets');
  const css = readdirSync(assets).filter((file) => file.endsWith('.css'))
    .map((file) => readFileSync(path.join(assets, file), 'utf8')).join('\n');
  const colors = [
    ...[...css.matchAll(/#([\da-f]{8}|[\da-f]{6}|[\da-f]{3,4})\b/gi)].map(([, hex]) => {
      const full = hex.length < 6 ? [...hex].map((c) => c + c).join('') : hex;
      return [0, 2, 4].map((i) => parseInt(full.slice(i, i + 2), 16));
    }),
    ...[...css.matchAll(/rgba?\(\s*(\d+)[\s,]+(\d+)[\s,]+(\d+)/g)].map(([, ...rgb]) => rgb.map(Number)),
  ];
  assert.ok(colors.length > 50);
  const loud = colors.filter((rgb) => Math.max(...rgb) - Math.min(...rgb) > 100);
  assert.deepEqual([...new Set(loud.map(String))], []);
});

/** The lowest text contrast inside each element that matches, as [text, ratio]. */
const contrasts = (page, selector) => page.locator(selector).evaluateAll((nodes) => {
  const pixel = document.createElement('canvas').getContext('2d', { willReadFrequently: true });
  const over = (color, below) => {
    pixel.clearRect(0, 0, 1, 1);
    pixel.fillStyle = `rgb(${below.join()})`;
    pixel.fillRect(0, 0, 1, 1);
    pixel.fillStyle = color;
    pixel.fillRect(0, 0, 1, 1);
    return [...pixel.getImageData(0, 0, 1, 1).data].slice(0, 3);
  };
  const luminance = (rgb) => rgb
    .map((v) => (v / 255 <= 0.03928 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4))
    .reduce((sum, v, i) => sum + v * [0.2126, 0.7152, 0.0722][i], 0);
  const surface = (el) => {
    const layers = [];
    for (let e = el; e; e = e.parentElement) layers.unshift(getComputedStyle(e).backgroundColor);
    return layers.reduce((below, color) => over(color, below), [255, 255, 255]);
  };
  return nodes.flatMap((node) => [node, ...node.querySelectorAll('*')])
    .filter((el) => el instanceof SVGSVGElement || [...el.childNodes].some((n) => n.nodeType === 3 && n.data.trim()))
    .map((el) => {
      const below = surface(el);
      const [hi, lo] = [luminance(over(getComputedStyle(el).color, below)), luminance(below)].sort((a, b) => b - a);
      return [el.textContent.trim() || 'icon', (hi + 0.05) / (lo + 0.05)];
    });
});

const project = { name: 'demo', agent_type: 'codex', platforms: [], sessions_count: 0, settings: {} };

for (const colorScheme of ['light', 'dark']) {
  test(`every platform in the pickers is readable in the ${colorScheme} theme`, async () => {
    const check = async (page) => {
      const tiles = page.getByRole('button', { name: /LINE/ });
      await tiles.waitFor();
      const found = await contrasts(page, 'button:has(> div.rounded-lg)');
      assert.ok(found.length >= 14 * 3, `only ${found.length} texts and icons found`);
      for (const [text, ratio] of found) assert.ok(ratio >= 4.5, `${text}: ${ratio.toFixed(2)}`);
      await page.context().close();
    };

    const detail = await app.open('/projects/demo', { colorScheme, api: { '/projects/demo': project } });
    await detail.getByRole('button', { name: 'Add platform' }).click();
    await check(detail);

    const list = await app.open('/projects', { colorScheme, api: { '/projects': { projects: [] } } });
    await list.getByRole('button', { name: 'Add project' }).click();
    await list.getByPlaceholder('my-project').fill('demo');
    await list.getByPlaceholder('/path/to/project').fill('/tmp/demo');
    await list.getByRole('button', { name: 'Next' }).click();
    await check(list);
  });
}
