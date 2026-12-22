import assert from 'node:assert/strict';
import { test } from 'node:test';
import { messageTime, shortTime } from './shortTime.js';

const now = new Date(2026, 11, 21, 0, 30);
const at = (...parts) => shortTime(new Date(...parts).toISOString(), 'en', now);

test('today shows the time, and yesterday the word even an hour ago', () => {
  assert.equal(at(2026, 11, 21, 0, 5), '00:05');
  assert.equal(at(2026, 11, 20, 23, 55), 'Yesterday');
  assert.equal(at(2026, 11, 20, 0, 0), 'Yesterday');
  assert.equal(shortTime(new Date(2026, 11, 20).toISOString(), 'zh', now), '昨天');
});

test('older times show the date, with the year when it is another one', () => {
  assert.equal(at(2026, 11, 7, 9), 'Dec 7');
  assert.equal(at(2025, 11, 7, 9), 'Dec 7, 2025');
});

test('a missing time shows nothing', () => {
  for (const missing of [undefined, '', 'nonsense', '0001-01-01T00:00:00Z']) assert.equal(shortTime(missing, 'en', now), '');
});

test('a message shows the day too when it is not from today', () => {
  const now = new Date(2026, 11, 22, 16, 0);
  const at = (...parts) => messageTime(new Date(...parts).toISOString(), 'en', now);
  assert.equal(at(2026, 11, 22, 9, 5), '09:05');
  assert.equal(at(2026, 11, 21, 23, 59), 'Yesterday 23:59');
  assert.equal(at(2026, 11, 1, 8, 0), 'Dec 1 08:00');
  assert.equal(messageTime('0001-01-01T00:00:00Z', 'en', now), '');
  assert.equal(messageTime(undefined, 'en', now), '');
});
