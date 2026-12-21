import test from 'node:test';
import assert from 'node:assert/strict';
import { restartAndWait, waitForService } from './waitForService.js';

const fast = { firstDelay: 0, interval: 1 };

test('waits through failures and stops at the first answer, even 401', async () => {
  const replies = [() => { throw new TypeError('refused'); }, () => ({ status: 502 }), () => ({ status: 401 })];
  let calls = 0;
  assert.equal(await waitForService(5000, { ...fast, fetch: async () => replies[calls++]() }), true);
  assert.equal(calls, 3);
});

const down = async () => { throw new TypeError('refused'); };

test('reports failure when the service has not come back by the time limit', async () => {
  assert.equal(await waitForService(20, { ...fast, fetch: down }), false);
  assert.equal(await waitForService(20, { ...fast, fetch: async () => ({ status: 502 }) }), false);
});

test('a restart that is accepted but never comes back is not a success', async () => {
  let restarts = 0;
  const restart = async () => { restarts++; };
  const stillDown = () => waitForService(20, { ...fast, fetch: down });
  assert.equal(await restartAndWait(restart, stillDown), 'no-answer');
  assert.equal(restarts, 1);

  // Trying again only checks; it doesn't restart a service that may still be starting.
  assert.equal(await restartAndWait(restart, stillDown, { accepted: true }), 'no-answer');
  assert.equal(await restartAndWait(restart, async () => true, { accepted: true }), 'done');
  assert.equal(restarts, 1);
});

test('a refused restart is reported without waiting', async () => {
  const wait = () => assert.fail('must not wait');
  assert.equal(await restartAndWait(down, wait), 'rejected');
});
