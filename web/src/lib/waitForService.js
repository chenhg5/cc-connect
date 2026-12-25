/**
 * Waits for the service to answer again after a restart. Resolves to false when it hasn't by maxMs.
 * Any answer below 500 counts: without a token the status call returns 401.
 */
export async function waitForService(maxMs, { fetch: request = fetch, firstDelay = 1500, interval = 500 } = {}) {
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const deadline = Date.now() + maxMs;
  await sleep(firstDelay);
  for (;;) {
    try {
      if ((await request('/api/v1/status')).status < 500) return true;
    } catch {
      // Still restarting.
    }
    if (Date.now() >= deadline) return false;
    await sleep(interval);
  }
}

/**
 * Restarts the service and waits for it. The result says what to tell the user:
 * 'done', 'rejected' (the restart request failed) or 'no-answer' (accepted, but the service hasn't come back).
 * After 'no-answer', pass `accepted: true` to only check again, so a slow start isn't interrupted by a second restart.
 */
export async function restartAndWait(restart, wait, { accepted = false } = {}) {
  if (!accepted) {
    try {
      await restart();
    } catch {
      return 'rejected';
    }
  }
  return (await wait()) ? 'done' : 'no-answer';
}
