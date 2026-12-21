import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const job = (description) => ({ id: description, project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description, enabled: true });
const main = (page) => page.locator('main');
const press = (page, name) => main(page).getByRole('button', { name }).click();
const project = { name: 'demo', settings: {}, workspace_mode: 'multi-workspace', workspace_base_dir: '/w' };

for (const { what, route, path, go, good, shows, empty } of [
  { what: 'home', route: '/', path: '/status', good: { version: 'v9' }, shows: 'v9' },
  { what: 'projects', route: '/projects', path: '/projects', good: { projects: [{ name: 'relay' }] }, shows: 'relay', empty: 'No projects configured' },
  { what: 'chats', route: '/chat', path: '/projects', good: { projects: [{ name: 'relay' }] }, shows: 'relay' },
  { what: 'jobs', route: '/cron', path: '/cron', good: { jobs: [job('Morning')] }, shows: 'Morning', empty: 'No scheduled jobs' },
  { what: 'providers', route: '/providers', path: '/providers', good: { providers: [{ name: 'relay' }] }, shows: 'relay', empty: 'No providers configured' },
  { what: 'suggested providers', route: '/providers', path: '/providers/presets', go: (p) => press(p, 'Presets'), good: { providers: [{ name: 'relay' }] }, shows: 'relay', empty: 'No presets available' },
  { what: 'skills', route: '/skills', path: '/skills', good: { projects: [{ project: 'relay', skills: [] }] }, shows: 'relay' },
  { what: 'raw configuration', route: '/system', path: '/config', go: (p) => press(p, /Raw Config/), good: { log: 'debug' }, shows: '"log": "debug"' },
  { what: 'channel bindings', route: '/projects/demo', path: '/projects/demo/workspaces', go: (p) => press(p, 'Workspaces'), good: { bindings: [{ channel_key: 'k', channel_name: 'relay', workspace: '/w/a' }] }, shows: 'relay', empty: 'No channels are bound' },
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

test('when a refresh fails, the list stays and a message says so', async () => {
  let answer = { jobs: [job('Morning')] };
  const page = await app.open('/cron', { api: { '/cron': () => answer } });
  await page.getByText('Morning').waitFor();
  answer = refusal(500, 'disk error');
  await page.getByRole('button', { name: 'Refresh' }).click();
  await page.getByRole('status').getByText("This couldn't be loaded").waitFor();
  assert.equal(await page.getByText('Morning').isVisible(), true);
  answer = { jobs: [job('Evening')] };
  await page.getByRole('button', { name: 'Refresh' }).click();
  await page.getByText('Evening').waitFor();
  await page.context().close();
});

test('an older answer that arrives late does not replace a newer one', async () => {
  const page = await app.open('/cron', { api: { '/cron': { jobs: [job('First')] } } });
  await page.getByText('First').waitFor();
  let releaseOld;
  const old = new Promise((resolve) => { releaseOld = resolve; });
  let calls = 0;
  await page.route('**/api/v1/cron', async (route) => {
    const name = ++calls === 1 ? 'Old' : 'New';
    if (name === 'Old') await old;
    await route.fulfill({ json: { ok: true, data: { jobs: [job(name)] } } });
  });
  const refresh = page.getByRole('button', { name: 'Refresh' });
  await refresh.click();
  await refresh.click();
  await page.getByText('New').waitFor();
  const late = page.waitForResponse('**/api/v1/cron');
  releaseOld();
  await (await late).finished();
  await page.waitForTimeout(100);
  assert.equal(await page.getByText('New').isVisible(), true);
  assert.equal(await page.getByText('Old').count(), 0);
  await page.context().close();
});

test('suggestions and the raw configuration are only loaded once they are opened', async () => {
  const asked = [];
  const note = (name) => () => { asked.push(name); return {}; };
  const api = { '/providers/presets': note('presets'), '/config': note('config') };
  const providers = await app.open('/providers', { api });
  assert.deepEqual(asked, []);
  await press(providers, 'Presets');
  await providers.getByText('No presets available').waitFor();
  await press(providers, 'My Providers');
  await press(providers, 'Presets');
  await providers.getByText('No presets available').waitFor();
  assert.deepEqual(asked, ['presets']);
  await providers.context().close();

  const system = await app.open('/system', { api });
  assert.deepEqual(asked, ['presets']);
  await press(system, /Raw Config/);
  await main(system).locator('pre').waitFor();
  assert.deepEqual(asked, ['presets', 'config']);
  await system.context().close();
});

test('changing the language does not load everything again', async () => {
  let calls = 0;
  const page = await app.open('/cron', { api: { '/cron': () => { calls++; return { jobs: [job('Morning')] }; } } });
  await page.getByRole('button', { name: 'Language' }).click();
  await page.getByRole('button', { name: 'ES', exact: true }).click();
  await page.getByText('Tareas programadas').first().waitFor();
  assert.equal(calls, 1);
  await page.context().close();
});
