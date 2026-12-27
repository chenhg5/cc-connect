import test from 'node:test';
import assert from 'node:assert/strict';
import { frameBelongsToView } from './bridgeFrameFilter.js';

const key = 'web:u1:u1';

test('tagged frames show only in the session they were sent for', () => {
  const view = { sessionKey: key, pickedSessionId: 's1', pickedIsActive: false };
  assert.equal(frameBelongsToView({ session_key: key, session_id: 's1' }, view), true);
  assert.equal(frameBelongsToView({ session_key: key, session_id: 's2' }, view), false);
  assert.equal(frameBelongsToView({ session_key: key, session_id: 's1' }, { ...view, pickedSessionId: '' }), false);
});

test('untagged frames belong to the active session', () => {
  assert.equal(frameBelongsToView({ session_key: key }, { sessionKey: key, pickedSessionId: '', pickedIsActive: false }), true);
  assert.equal(frameBelongsToView({ session_key: key }, { sessionKey: key, pickedSessionId: 's1', pickedIsActive: true }), true);
  assert.equal(frameBelongsToView({ session_key: key }, { sessionKey: key, pickedSessionId: 's1', pickedIsActive: false }), false);
});

test('frames of another chat never show', () => {
  const view = { sessionKey: key, pickedSessionId: 's1', pickedIsActive: true };
  assert.equal(frameBelongsToView({ session_key: 'web:u2:u2', session_id: 's1' }, view), false);
  assert.equal(frameBelongsToView({ session_key: 'web:u2:u2' }, view), false);
});
