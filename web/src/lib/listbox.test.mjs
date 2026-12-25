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

test('without a highlight, the arrow keys start at either end', () => {
  assert.equal(moveHighlight('ArrowDown', -1, 3), 0);
  assert.equal(moveHighlight('ArrowUp', -1, 3), 2);
});

test('a popup opens below, or above when it only fits there', () => {
  const popup = { width: 200, height: 100 };
  const viewport = { width: 400, height: 300 };
  assert.deepEqual(placePopup({ top: 10, bottom: 42, left: 20 }, popup, viewport), { top: 46, left: 20, maxHeight: 246 });
  assert.deepEqual(placePopup({ top: 220, bottom: 252, left: 20 }, popup, viewport), { top: 116, left: 20, maxHeight: 208 });
  assert.equal(placePopup({ top: 10, bottom: 42, left: 380 }, popup, viewport).left, 192);
});

test('a popup that fits on neither side shrinks into the roomier one', () => {
  const popup = { width: 200, height: 264 };
  const viewport = { width: 1000, height: 500 };
  assert.deepEqual(placePopup({ top: 226, bottom: 258, left: 20 }, popup, viewport), { top: 262, left: 20, maxHeight: 230 });
  assert.deepEqual(placePopup({ top: 250, bottom: 282, left: 20 }, popup, viewport), { top: 8, left: 20, maxHeight: 238 });
});

test('a popup stays on screen when its field is scrolled away', () => {
  const popup = { width: 200, height: 264 };
  const viewport = { width: 1000, height: 500 };
  for (const top of [-900, -40, 490, 900]) {
    const spot = placePopup({ top, bottom: top + 32, left: 20 }, popup, viewport);
    assert.ok(spot.top >= 8 && spot.top + Math.min(popup.height, spot.maxHeight) <= 492, `field at ${top}`);
  }
});
