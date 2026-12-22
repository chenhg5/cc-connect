import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const job = (description) => ({ id: description, project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description, enabled: true });
const main = (page) => page.locator('main');
const openTab = (page, name) => main(page).getByRole('tab', { name }).click();
const press = (page, name) => main(page).getByRole('button', { name }).click();
const project = { name: 'demo', settings: {}, workspace_mode: 'multi-workspace', workspace_base_dir: '/w' };

for (const { what, route, path, go, good, shows, empty } of [
  { what: 'home', route: '/', path: '/status', good: { uptime_seconds: 7200 }, shows: 'Running for 2 hours' },
  { what: 'projects', route: '/projects', path: '/projects', good: { projects: [{ name: 'relay' }] }, shows: 'relay', empty: 'No projects configured' },
  { what: 'chats', route: '/chats', path: '/projects', good: { projects: [{ name: 'relay' }] }, shows: 'relay' },
  { what: 'jobs', route: '/schedule', path: '/cron', good: { jobs: [job('Morning')] }, shows: 'Morning', empty: 'No scheduled jobs' },
  { what: 'providers', route: '/settings/providers', path: '/providers', good: { providers: [{ name: 'relay' }] }, shows: 'relay', empty: 'No providers configured' },
  { what: 'suggested providers', route: '/settings/providers', path: '/providers/presets', go: (p) => openTab(p, 'Presets'), good: { providers: [{ name: 'relay' }] }, shows: 'relay', empty: 'No presets available' },
  { what: 'skills', route: '/settings/skills', path: '/skills', good: { projects: [{ project: 'relay', skills: [] }] }, shows: 'relay' },
  { what: 'raw configuration', route: '/settings', path: '/config', go: (p) => press(p, /Raw Config/), good: { log: 'debug' }, shows: '"log": "debug"' },
  { what: 'channel bindings', route: '/projects/demo', path: '/projects/demo/workspaces', go: (p) => openTab(p, 'Workspaces'), good: { bindings: [{ channel_key: 'k', channel_name: 'relay', workspace: '/w/a' }] }, shows: 'relay', empty: 'No channels are bound' },
]) {
  test(`a failure to load the ${what} is not shown as empty, and Retry loads them`, async () => {
    let answer = refusal(500, 'disk error');
    const page = await app.open(route, { api: { '/projects/demo': project, '/projects': { projects: [] }, [path]: () => answer } });
    await go?.(page);
    const alert = main(page).getByRole('alert');
    await alert.getByText("This couldn't be loaded").waitFor();
    if (empty) assert.equal(await page.getByText(empty).count(), 0);
    answer = good;
    await alert.getByRole('button', { name: 'Retry' }).click();
    await main(page).getByText(shows).first().waitFor();
    assert.equal(await alert.count(), 0);
    await page.context().close();
  });
}

test('after a failed refresh the list is marked as out of date until a refresh works', async () => {
  let answer = { jobs: [job('Morning')] };
  const page = await app.open('/schedule', { api: { '/cron': () => answer } });
  const refresh = () => page.getByRole('button', { name: 'Refresh' }).click();
  const message = page.getByRole('status').getByText("This couldn't be loaded");
  const mark = main(page).getByText('This may be out of date');
  await page.getByText('Morning').waitFor();
  assert.equal(await mark.count(), 0);

  answer = refusal(500, 'disk error');
  await refresh();
  await message.waitFor();
  assert.equal(await page.getByText('Morning').isVisible(), true);
  await page.getByRole('status').getByRole('button', { name: 'Close' }).click();
  await message.waitFor({ state: 'detached' });
  assert.equal(await mark.isVisible(), true);

  await main(page).getByRole('button', { name: 'Retry' }).click();
  await message.waitFor();
  assert.equal(await mark.isVisible(), true);

  answer = { jobs: [job('Evening')] };
  await main(page).getByRole('button', { name: 'Retry' }).click();
  await page.getByText('Evening').waitFor();
  assert.equal(await mark.count(), 0);
  await page.context().close();
});

/** Holds the requests for a path. Returns those that arrived and those the page cancelled. */
async function hold(page, path) {
  const arrived = [];
  const cancelled = [];
  page.on('requestfailed', (request) => {
    if (request.url().endsWith(path) && request.failure().errorText === 'net::ERR_ABORTED') cancelled.push(request);
  });
  await page.route(`**/api/v1${path}`, (route) => { arrived.push(route); });
  const until = async (list, count) => { while (list.length < count) await page.waitForTimeout(20); };
  return { arrived, arrive: (count) => until(arrived, count), cancel: (count) => until(cancelled, count) };
}

test('a newer load cancels the older one', async () => {
  const page = await app.open('/schedule', { api: { '/cron': { jobs: [job('First')] } } });
  const held = await hold(page, '/cron');
  const refresh = page.getByRole('button', { name: 'Refresh' });
  // The page and the navigation both ask.
  await refresh.click();
  await held.arrive(2);
  await refresh.click();
  await held.cancel(2);
  await held.arrive(4);
  for (const route of held.arrived.slice(2)) await route.fulfill({ json: { ok: true, data: { jobs: [job('New')] } } });
  await page.getByText('New').waitFor();
  await page.context().close();
});

test('leaving the page cancels its requests without a message', async () => {
  const page = await app.open('/schedule', { api: { '/cron': { jobs: [job('First')] } } });
  const held = await hold(page, '/cron');
  await page.getByRole('button', { name: 'Refresh' }).click();
  await held.arrive(1);
  await page.getByRole('link', { name: 'Projects', exact: true }).click();
  await held.cancel(1);
  await page.waitForTimeout(100);
  assert.equal(await page.getByRole('status').getByRole('button').count(), 0);
  await page.context().close();
});

test('another project cancels the requests for the one before it', async () => {
  const page = await app.open('/projects/demo', {
    api: { '/projects/demo': project, '/projects/other': { ...project, name: 'other' }, '/projects/other/workspaces': { bindings: [{ channel_key: 'k', channel_name: 'relay', workspace: '/w' }] } },
  });
  const held = await hold(page, '/projects/demo/workspaces');
  await openTab(page, 'Workspaces');
  await held.arrive(1);
  await page.evaluate(() => {
    history.pushState({}, '', '/projects/other');
    dispatchEvent(new PopStateEvent('popstate'));
  });
  await held.cancel(1);
  await openTab(page, 'Workspaces');
  await main(page).getByText('relay').waitFor();
  await page.context().close();
});

test('a refresh cancelled by closing a section is made up for when it opens again', async () => {
  let log = 'debug';
  const page = await app.open('/settings', { api: { '/config': () => ({ log }) } });
  await press(page, /Raw Config/);
  await page.getByText('"log": "debug"').waitFor();
  log = 'warn';
  const held = await hold(page, '/config');
  await page.getByRole('button', { name: 'Refresh' }).click();
  await held.arrive(1);
  await press(page, /Raw Config/);
  await held.cancel(1);
  await page.unroute('**/api/v1/config');
  await press(page, /Raw Config/);
  await page.getByText('"log": "warn"').waitFor();
  await page.context().close();
});

test('suggestions and the raw configuration are only loaded once they are opened', async () => {
  const asked = [];
  const note = (name) => () => { asked.push(name); return {}; };
  const api = { '/providers/presets': note('presets'), '/config': note('config') };
  const providers = await app.open('/settings/providers', { api });
  assert.deepEqual(asked, []);
  await openTab(providers, 'Presets');
  await providers.getByText('No presets available').waitFor();
  await openTab(providers, 'My Providers');
  await openTab(providers, 'Presets');
  await providers.getByText('No presets available').waitFor();
  assert.deepEqual(asked, ['presets']);
  await providers.context().close();

  const system = await app.open('/settings', { api });
  assert.deepEqual(asked, ['presets']);
  await press(system, /Raw Config/);
  await main(system).locator('pre').waitFor();
  assert.deepEqual(asked, ['presets', 'config']);
  await system.context().close();
});

test('changing the language does not load everything again', async () => {
  let calls = 0;
  const page = await app.open('/settings', { api: { '/config': () => { calls++; return { log: 'debug' }; } } });
  await press(page, /Raw Config/);
  await page.getByText('"log": "debug"').waitFor();
  await page.getByRole('combobox', { name: 'Interface language' }).click();
  await page.getByRole('option', { name: 'Español' }).click();
  await page.getByRole('heading', { name: 'Ajustes', exact: true }).waitFor();
  assert.equal(calls, 1);
  await page.context().close();
});
