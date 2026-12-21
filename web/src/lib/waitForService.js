/**
 * Resolves once the service answers again after a restart, or after maxMs.
 * Any answer below 500 counts: without a token the status call returns 401.
 */
export async function waitForService(maxMs, { fetch: request = fetch, firstDelay = 1500, interval = 500 } = {}) {
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const deadline = Date.now() + maxMs;
  await sleep(firstDelay);
  for (;;) {
    try {
      if ((await request('/api/v1/status')).status < 500) return;
    } catch {
      // Still restarting.
    }
    if (Date.now() >= deadline) return;
    await sleep(interval);
  }
}
