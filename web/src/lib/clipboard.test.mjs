import test from 'node:test';
import assert from 'node:assert/strict';
import { copyText } from './clipboard.js';

function stubBrowser(t, { clipboard, execCommand }) {
  const area = { style: {}, setAttribute() {}, select() {}, remove() { area.removed = true; } };
  const document = { createElement: () => area, body: { appendChild() {} }, activeElement: null, execCommand };
  for (const [name, value] of Object.entries({ navigator: { clipboard }, document })) {
    const original = Object.getOwnPropertyDescriptor(globalThis, name);
    Object.defineProperty(globalThis, name, { value, configurable: true });
    t.after(() => (original ? Object.defineProperty(globalThis, name, original) : delete globalThis[name]));
  }
  return area;
}

test('uses the clipboard API when it is available', async (t) => {
  let copied;
  stubBrowser(t, { clipboard: { writeText: async (text) => { copied = text; } }, execCommand: () => assert.fail() });
  assert.equal(await copyText('hello'), true);
  assert.equal(copied, 'hello');
});

test('falls back on plain HTTP, where the clipboard API is missing', async (t) => {
  const area = stubBrowser(t, { clipboard: undefined, execCommand: () => true });
  assert.equal(await copyText('hello'), true);
  assert.equal(area.value, 'hello');
  assert.equal(area.removed, true);
});

test('reports failure when nothing was copied', async (t) => {
  stubBrowser(t, { clipboard: { writeText: async () => { throw new Error('denied'); } }, execCommand: () => false });
  assert.equal(await copyText('hello'), false);
});

test('copies from inside an open dialog, because the rest of the page is inert', async (t) => {
  const area = stubBrowser(t, { clipboard: undefined, execCommand: () => true });
  let parent;
  document.activeElement = { closest: () => ({ appendChild(node) { parent = node; } }), focus() {} };
  assert.equal(await copyText('hello'), true);
  assert.equal(parent, area);
});
