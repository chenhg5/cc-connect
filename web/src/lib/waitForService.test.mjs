import test from 'node:test';
import assert from 'node:assert/strict';
import { waitForService } from './waitForService.js';

const fast = { firstDelay: 0, interval: 1 };

test('waits through failures and stops at the first answer, even 401', async () => {
  const replies = [() => { throw new TypeError('refused'); }, () => ({ status: 502 }), () => ({ status: 401 })];
  let calls = 0;
  await waitForService(5000, { ...fast, fetch: async () => replies[calls++]() });
  assert.equal(calls, 3);
});

test('gives up after the time limit', async () => {
  await waitForService(20, { ...fast, fetch: async () => { throw new TypeError('refused'); } });
});
