import test from 'node:test';
import assert from 'node:assert/strict';
import { isComposing } from './ime.js';

test('Enter that picks an input method candidate is recognised', () => {
  assert.equal(isComposing({ nativeEvent: { isComposing: true, keyCode: 13 } }), true);
  assert.equal(isComposing({ nativeEvent: { isComposing: false, keyCode: 229 } }), true, 'Safari');
  assert.equal(isComposing({ isComposing: true }), true, 'plain DOM event');
});

test('an ordinary Enter is not composing', () => {
  assert.equal(isComposing({ nativeEvent: { isComposing: false, keyCode: 13 } }), false);
});
