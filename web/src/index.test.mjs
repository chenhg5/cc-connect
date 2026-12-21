import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { test } from 'node:test';

const css = readFileSync(new URL('./index.css', import.meta.url), 'utf8');

function tokens(selector) {
  const start = css.indexOf(`\n${selector} {`);
  const block = css.slice(start, css.indexOf('\n}', start));
  return Object.fromEntries(
    [...block.matchAll(/--([\w-]+): (\d+) (\d+) (\d+);/g)].map(([, name, ...rgb]) => [name, rgb.map(Number)]),
  );
}

function luminance(rgb) {
  const [r, g, b] = rgb.map((v) => (v / 255 <= 0.03928 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4));
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast(a, b) {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
}

for (const [theme, selector] of [['light', ':root'], ['dark', '.dark']]) {
  test(`${theme} text colours are readable on every surface`, () => {
    const color = tokens(selector);
    for (const text of ['ink', 'ink-2', 'ink-3', 'tint', 'bad', 'warn', 'gray-400', 'gray-500']) {
      for (const surface of ['canvas', 'side', 'group', 'control', 'menu']) {
        const ratio = contrast(color[text], color[surface]);
        assert.ok(ratio >= 4.5, `${text} on ${surface}: ${ratio.toFixed(2)}`);
      }
    }
    for (const fill of ['accent', 'accent-dim', 'accent-press']) {
      assert.ok(contrast(color['accent-on'], color[fill]) >= 4.5, `text on ${fill}`);
    }
  });

  test(`${theme} colours are not highly saturated`, () => {
    for (const [name, rgb] of Object.entries(tokens(selector))) {
      assert.ok(Math.max(...rgb) - Math.min(...rgb) <= 100, `${name} is too saturated`);
    }
  });
}

test('both themes define the same tokens', () => {
  assert.deepEqual(Object.keys(tokens(':root')).sort(), Object.keys(tokens('.dark')).sort());
});

test('components use only the shared type scale', () => {
  const root = new URL('./', import.meta.url);
  for (const file of readdirSync(root, { recursive: true })) {
    // pages/Sessions is unused and goes away in #2803.
    if (!file.endsWith('.tsx') || file.startsWith('pages/Sessions')) continue;
    const found = readFileSync(new URL(file, root), 'utf8').match(/\btext-\[[\d.]+(?:px|r?em)\]/);
    assert.equal(found?.[0], undefined, `${file} sets its own font size`);
  }
});
