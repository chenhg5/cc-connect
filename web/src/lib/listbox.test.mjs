import assert from 'node:assert/strict';
import { test } from 'node:test';
import { findByText, moveHighlight, placePopup } from './listbox.js';

test('arrow keys wrap, Home, End and Page keys do not', () => {
  assert.equal(moveHighlight('ArrowDown', 2, 3), 0);
  assert.equal(moveHighlight('ArrowUp', 0, 3), 2);
  assert.equal(moveHighlight('Home', 2, 3), 0);
  assert.equal(moveHighlight('End', 0, 3), 2);
  assert.equal(moveHighlight('PageDown', 1, 3), 2);
  assert.equal(moveHighlight('PageUp', 1, 3), 0);
  assert.equal(moveHighlight('a', 0, 3), null);
  assert.equal(moveHighlight('ArrowDown', 0, 0), null);
});

test('typing finds an option by its first letters', () => {
  const labels = ['Claude Code', 'Codex', 'Cursor', 'Gemini'];
  assert.equal(findByText(labels, 'g', 0), 3);
  assert.equal(findByText(labels, 'c', 0), 1);
  assert.equal(findByText(labels, 'cc', 1), 2);
  assert.equal(findByText(labels, 'c', 2), 0);
  assert.equal(findByText(labels, 'co', 1), 1);
  assert.equal(findByText(labels, 'x', 0), -1);
  assert.equal(findByText(labels, 'c', -1), 0);
  assert.equal(findByText([], 'c', 0), -1);
});

test('a popup opens below, above when needed, and stays on screen', () => {
  const popup = { width: 200, height: 100 };
  const viewport = { width: 400, height: 300 };
  assert.deepEqual(placePopup({ top: 10, bottom: 42, left: 20 }, popup, viewport), { top: 46, left: 20 });
  assert.deepEqual(placePopup({ top: 220, bottom: 252, left: 20 }, popup, viewport), { top: 116, left: 20 });
  assert.deepEqual(placePopup({ top: 60, bottom: 250, left: 380 }, popup, viewport), { top: 254, left: 192 });
});
