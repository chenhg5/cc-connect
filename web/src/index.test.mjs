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
      for (const surface of ['canvas', 'side', 'group', 'card', 'control', 'menu']) {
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

const root = new URL('./', import.meta.url);
const components = readdirSync(root, { recursive: true })
  .filter((file) => file.endsWith('.tsx'))
  .map((file) => [file, readFileSync(new URL(file, root), 'utf8')]);

test('components use only the shared type scale', () => {
  for (const [file, source] of components) {
    assert.equal(source.match(/\btext-\[[\d.]+(?:px|r?em)\]/)?.[0], undefined, `${file} sets its own font size`);
  }
});

test('icons come from one set, in three sizes, and never from emoji', () => {
  for (const [file, source] of components) {
    assert.ok(!source.includes('lucide-react'), `${file} uses the old icon set`);
    for (const [tag, size] of source.matchAll(/<\w*Icon\b[^>]*?\bsize=\{(\d+)\}/g)) {
      assert.ok(['16', '18', '22'].includes(size), `${file}: ${tag}`);
    }
    // Only the ellipsis may be bold: it is too faint otherwise.
    for (const [tag, name, weight] of source.matchAll(/<(\w*Icon)\b[^>]*?\bweight=["{']+(\w+)/g)) {
      assert.ok(weight === 'regular' || (weight === 'bold' && name === 'DotsThreeIcon'), `${file}: ${tag}`);
    }
    assert.equal(source.match(/[\u2600-\u27bf\u{1f300}-\u{1faff}]/u)?.[0], undefined, `${file} contains an emoji`);
  }
});

test('buttons have either words or an icon, never both', () => {
  for (const [file, source] of components) {
    for (const [button] of source.matchAll(/<Button\b[\s\S]*?<\/Button>/g)) {
      assert.ok(!/<\w+Icon\b/.test(button), `${file}: ${button}`);
    }
    for (const [link] of source.matchAll(/<(a|Link)\b(?:(?!<\/\1>)[\s\S])*?buttonClass\([\s\S]*?<\/\1>/g)) {
      assert.ok(!/<\w+Icon\b/.test(link), `${file}: ${link}`);
    }
  }
});
