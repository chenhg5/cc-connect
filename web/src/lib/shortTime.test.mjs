import assert from 'node:assert/strict';
import { test } from 'node:test';
import { shortTime } from './shortTime.js';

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
