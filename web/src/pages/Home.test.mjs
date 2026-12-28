import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const project = (name, extra) => ({ name, agent_type: 'claudecode', platforms: ['line', 'bridge'], sessions_count: 1, ...extra });
const chat = (id, day, extra) => ({ id, name: id, session_key: 'line:1', platform: 'line', updated_at: `2020-03-${day}T12:00:00Z`, ...extra });
const job = (id, extra) => ({ id, project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: id, enabled: true, last_run: '2020-03-07T12:00:00Z', ...extra });
const api = {
  '/status': { version: 'v1.4.0', uptime_seconds: 6 * 86400, connected_platforms: ['line', 'bridge'] },
  '/projects': { projects: [project('webshop', { agent_type: 'newagent', platforms: ['bridge'], sessions_count: 2 }), project('demo')] },
  '/projects/demo/sessions': { sessions: [chat('Older', '05')] },
  '/projects/webshop/sessions': { sessions: [
    chat('Newest', '07', { last_message: { role: 'assistant', content: '**Done.** All `212` tests\npass' } }),
    chat('s/1', '02', { name: '', chat_name: '#dev', user_name: 'Mia' }),
  ] },
  '/cron': { jobs: [] },
};
const section = (page, name) => page.locator('main section').filter({ has: page.getByRole('heading', { name }) });
const rows = async (list) => (await list.getByRole('listitem').allInnerTexts()).map((text) => text.split('\n').filter(Boolean));

test('home sums up the server, the newest chats of all projects and the projects', async () => {
  const page = await app.open('/', { api });
  await page.getByText('Running for 6 days with 2 projects and 1 chat app.').waitFor();
  assert.deepEqual(await rows(section(page, 'Recent chats')), [
    ['Newest', 'Done. All 212 tests pass', 'webshop', 'LINE', 'Mar 7, 2020'],
    ['Older', 'No messages yet', 'demo', 'LINE', 'Mar 5, 2020'],
    ['#dev · Mia', 'No messages yet', 'webshop', 'LINE', 'Mar 2, 2020'],
  ]);
  assert.deepEqual(await rows(section(page, 'Projects')), [
    ['demo', 'Claude Code on LINE', '1 chat'],
    ['webshop', 'newagent', '2 chats'],
  ]);
  assert.equal(await page.getByText('Needs attention').count(), 0);

  await page.getByRole('link', { name: /#dev/ }).click();
  await page.waitForURL('**/chats/webshop/s%2F1');
  await page.context().close();
});

for (const [device, options] of Object.entries({ desktop: {}, phone })) {
  test(`failed jobs and chat apps with a problem come first on a ${device}`, async () => {
    const page = await app.open('/', { ...options, api: {
      ...api,
      '/status': { ...api['/status'], degraded_platforms: [{ name: 'feishu', reason: 'token expired', since: '2020-03-07T12:00:00Z' }] },
      '/cron': { jobs: [job('Backup', { last_error: 'exit 1' }), job('Paused', { last_error: 'exit 1', enabled: false }), job('Fine')] },
    } });
    const attention = section(page, 'Needs attention');
    await attention.getByText('Backup failed').waitFor();
    assert.equal(await attention.getByRole('listitem').count(), 2);
    assert.equal(await attention.getByText("Feishu isn't working properly").isVisible(), true);
    assert.equal(await attention.getByText('token expired').isVisible(), false);
    await attention.getByText('Details').first().click();
    assert.equal(await attention.getByText('token expired').isVisible(), true);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);

    await attention.getByRole('link', { name: 'Open schedule' }).click();
    await page.waitForURL('**/schedule#job-Backup');
    await page.context().close();
  });
}

test('chats and jobs that cannot be read are named, and the rest still shows', async () => {
  let broken = true;
  const page = await app.open('/', { api: {
    ...api,
    '/projects/demo/sessions': () => (broken ? refusal(500, 'bad file') : api['/projects/demo/sessions']),
    '/cron': () => (broken ? refusal(500, 'disk error') : { jobs: [] }),
  } });
  const attention = section(page, 'Needs attention');
  await attention.getByText('The chats of demo couldn\'t be loaded').waitFor();
  assert.equal(await attention.getByText("Scheduled jobs couldn't be checked").isVisible(), true);
  assert.equal(await page.getByText('Done. All 212 tests pass').isVisible(), true);

  broken = false;
  await attention.getByRole('button', { name: 'Retry' }).first().click();
  await attention.waitFor({ state: 'detached' });
  assert.equal(await page.getByText('Older').isVisible(), true);
  await page.context().close();
});

test('a server without a scheduler is not a problem', async () => {
  const page = await app.open('/', { api: { ...api, '/cron': refusal(503, 'cron scheduler not available') } });
  await page.getByText('Recent chats').waitFor();
  assert.equal(await page.getByText('Needs attention').count(), 0);
  await page.context().close();
});

test('without projects, home says what a project is and leads to adding one', async () => {
  const page = await app.open('/', { api: { ...api, '/projects': { projects: [] } } });
  await page.getByText('No projects yet').waitFor();
  assert.equal(await page.getByText('Recent chats').count(), 0);
  await page.locator('main').getByRole('link', { name: 'Add Project' }).click();
  await page.waitForURL('**/projects');
  await page.context().close();
});

test('a chat app with a problem in several projects is listed once, and goes away when it recovers', async () => {
  const problem = (name, reason, day) => ({ name, reason, since: `2020-03-${day}T12:00:00Z` });
  let degraded = [problem('feishu', 'token expired', '07'), problem('feishu', 'app disabled', '05'), problem('cloud_web', 'no answer', '06')];
  const page = await app.open('/', { api: { ...api, '/status': () => ({ ...api['/status'], degraded_platforms: degraded }) } });
  const attention = section(page, 'Needs attention');
  await attention.waitFor();
  const titles = async () => (await rows(attention)).map((row) => [row[0], row.at(-1)]);
  assert.deepEqual(await titles(), [["Feishu isn't working properly", 'Mar 5, 2020'], ["Cloud Web isn't working properly", 'Mar 6, 2020']]);
  await attention.getByText('Details').first().click();
  assert.equal(await attention.getByText('token expired app disabled').isVisible(), true);

  degraded = [degraded[2]];
  await page.getByRole('button', { name: 'Refresh' }).click();
  await attention.getByText('Feishu').waitFor({ state: 'detached' });
  assert.deepEqual(await titles(), [["Cloud Web isn't working properly", 'Mar 6, 2020']]);
  await page.context().close();
});

test('the small links are easy to tap on a phone', async () => {
  const page = await app.open('/', { ...phone, api });
  const link = page.getByRole('link', { name: 'All chats' });
  const box = await link.boundingBox();
  const at = { x: box.x + box.width / 2, y: box.y + box.height / 2 };
  const hits = (dy) => link.evaluate((n, [x, y]) => n === document.elementFromPoint(x, y), [at.x, at.y + dy]);
  assert.deepEqual([await hits(-21.5), await hits(21.5)], [true, true]);
  await page.context().close();
});


test('live usage shows counts and clears them when access is unavailable', async () => {
  let available = true;
  const page = await app.open('/', { api: {
    ...api,
    '/usage/live': () => available
      ? { active_users: 12, running_users: 8, queued_users: 5, running_requests: 19, queued_requests: 10 }
      : refusal(403, 'live usage requires a management token'),
  } });
  const usage = section(page, 'Live usage');
  await usage.getByText('12', { exact: true }).waitFor();
  assert.equal(await usage.getByText('8', { exact: true }).isVisible(), true);
  assert.equal(await usage.getByText('5', { exact: true }).isVisible(), true);
  assert.equal(await usage.getByText('Requests · 19').isVisible(), true);
  assert.equal(await usage.getByText('Requests · 10').isVisible(), true);

  available = false;
  await page.getByRole('button', { name: 'Refresh' }).click();
  await usage.getByText('Usage unavailable').waitFor();
  assert.equal(await usage.getByText('12', { exact: true }).count(), 0);
  assert.equal(await usage.getByText('—', { exact: true }).count(), 3);

  available = true;
  await page.getByRole('button', { name: 'Refresh' }).click();
  await usage.getByText('12', { exact: true }).waitFor();
  await page.context().close();
});
