import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from '../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const names = Array.from({ length: 10 }, (_, i) => `project-${i}`);
const chat = (name) => ({ id: name, session_key: `line:${name}`, platform: 'line', name: `Chat of ${name}`, updated_at: '2026-01-01T00:00:00Z' });
const api = {
  '/status': { version: 'v1.4.0', uptime_seconds: 7200 },
  '/projects': { projects: names.map((name) => ({ name })) },
  '/cron': { jobs: [] },
  ...Object.fromEntries(names.map((name) => [`/projects/${name}/sessions`, { sessions: [chat(name)] }])),
};
const reads = (list) => list.filter((path) => path === '/status' || path === '/projects' || path.endsWith('/sessions')).sort();
const all = ['/status', '/projects', ...names.map((name) => `/projects/${name}/sessions`)].sort();

/** Notes the API paths that the page asks for. */
function note(page) {
  const asked = [];
  page.on('request', (request) => {
    const { pathname } = new URL(request.url());
    if (pathname.startsWith('/api/v1')) asked.push(pathname.replace('/api/v1', ''));
  });
  return asked;
}

test('the navigation and the home page read the same things once', async () => {
  let asked;
  const page = await app.open('/', { api, prepare: (p) => { asked = note(p); } });
  assert.deepEqual(reads(asked), all);
  asked.length = 0;
  await page.locator('main').getByRole('button', { name: 'Refresh' }).click();
  await page.waitForLoadState('networkidle');
  await page.waitForTimeout(300);
  assert.deepEqual(reads(asked), all);
  await page.context().close();
});

for (const route of ['/', '/chats', '/schedule']) {
  test(`${route} reads the chats of at most four projects at once`, async () => {
    let open = 0;
    let most = 0;
    const page = await app.open(route, {
      api,
      prepare: (p) => p.route('**/sessions', async (request) => {
        most = Math.max(most, ++open);
        await new Promise((resolve) => { setTimeout(resolve, 60); });
        open--;
        await request.fallback();
      }),
    });
    await page.locator('aside, nav').getByText('project-9').first().waitFor();
    assert.equal(most, 4);
    await page.context().close();
  });
}

test('the navigation loads nothing while the page is hidden, and catches up when it is shown', async () => {
  let asked;
  const page = await app.open('/settings', {
    api,
    prepare: async (p) => {
      asked = note(p);
      await p.addInitScript(() => {
        window.away = true;
        Object.defineProperty(document, 'hidden', { get: () => window.away });
      });
    },
  });
  const sessions = () => asked.filter((path) => path.endsWith('/sessions')).length;
  assert.equal(sessions(), 0);
  await page.evaluate(() => { window.away = false; document.dispatchEvent(new Event('visibilitychange')); });
  await page.locator('aside, nav').getByText('project-9').first().waitFor();
  assert.equal(sessions(), names.length);

  // A change on this page, such as a job that ends in the background, waits as well.
  await page.evaluate(() => { window.away = true; });
  await page.locator('main').getByRole('button', { name: 'Refresh' }).click();
  await page.waitForTimeout(300);
  assert.equal(sessions(), names.length);
  await page.context().close();
});

test('leaving a page does not cancel what the navigation is still waiting for', async () => {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  const page = await app.open('/', {
    api,
    waitUntil: 'load',
    prepare: (p) => p.route('**/api/v1/projects', async (request) => { await held; await request.fallback(); }),
  });
  await page.getByRole('link', { name: 'Settings', exact: true }).first().click();
  await page.getByRole('heading', { name: 'Settings', exact: true }).waitFor();
  release();
  await page.locator('aside, nav').getByText('project-9').first().waitFor();
  await page.context().close();
});

test('after a change, nobody is given an answer from before it', async () => {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  let saved = false;
  let first = true;
  const page = await app.open('/settings', {
    api: { ...api, '/settings': (method) => { if (method !== 'GET') saved = true; return { language: 'en' }; } },
    waitUntil: 'load',
    prepare: (p) => p.route('**/api/v1/projects', async (request) => {
      const json = { ok: true, data: { projects: [{ name: saved ? 'after' : 'before' }] } };
      if (first) { first = false; await held; }
      await request.fulfill({ json }).catch(() => {});
    }),
  });
  await page.locator('main').getByRole('switch').first().click();
  await page.locator('main').getByRole('button', { name: 'Save' }).click();
  await page.locator('aside, nav').getByText('after').first().waitFor();
  release();
  await page.waitForTimeout(200);
  assert.equal(await page.locator('aside, nav').getByText('before', { exact: true }).count(), 0);
  await page.context().close();
});
