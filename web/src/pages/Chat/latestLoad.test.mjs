import test from 'node:test';
import assert from 'node:assert/strict';
import { createLatestLoadGuard, runLatestLoad } from './latestLoad.js';

function deferred() {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
}

test('navigating A then B keeps B when the responses come back in reverse order', async () => {
  const guard = createLatestLoadGuard();
  const shown = [];
  const a = deferred();
  const b = deferred();

  const loadA = runLatestLoad(guard, () => a.promise, (s) => shown.push(s));
  const loadB = runLatestLoad(guard, () => b.promise, (s) => shown.push(s));
  b.resolve('session-b');
  a.resolve('session-a');

  assert.equal(await loadB, true);
  assert.equal(await loadA, false);
  assert.deepEqual(shown, ['session-b']);
});

test('a drawer pick wins over a slower route load that started first', async () => {
  const guard = createLatestLoadGuard();
  const shown = [];
  const route = deferred();
  const pick = deferred();

  const routeLoad = runLatestLoad(guard, () => route.promise, (s) => shown.push(s));
  const pickLoad = runLatestLoad(guard, () => pick.promise, (s) => shown.push(s));
  pick.resolve('picked');
  await pickLoad;
  route.resolve('latest-by-time');
  await routeLoad;

  assert.deepEqual(shown, ['picked']);
});

test('in-order responses are all applied', async () => {
  const guard = createLatestLoadGuard();
  const shown = [];
  await runLatestLoad(guard, async () => 'a', (s) => shown.push(s));
  await runLatestLoad(guard, async () => 'b', (s) => shown.push(s));
  assert.deepEqual(shown, ['a', 'b']);
});

test('starting a newer load without a response (e.g. /new) invalidates the pending one', async () => {
  const guard = createLatestLoadGuard();
  const shown = [];
  const slow = deferred();
  const pending = runLatestLoad(guard, () => slow.promise, (s) => shown.push(s));
  guard.begin();
  slow.resolve('stale');
  assert.equal(await pending, false);
  assert.deepEqual(shown, []);
});
