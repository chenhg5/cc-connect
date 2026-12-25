import assert from 'node:assert/strict';
import { test } from 'node:test';
import { formatDuration } from './duration.js';

test('a duration shows its largest unit in the right language', () => {
  assert.equal(formatDuration(5, 'en'), '1 minute');
  assert.equal(formatDuration(3599, 'en'), '59 minutes');
  assert.equal(formatDuration(3600, 'en'), '1 hour');
  assert.equal(formatDuration(6.9 * 86400, 'en'), '6 days');
  assert.equal(formatDuration(3 * 86400, 'ru'), '3 дня');
});
