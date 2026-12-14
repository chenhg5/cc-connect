// What people do on the pages: change settings, start chats, add providers and apps, sign in.
import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp, refusal } from '../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

/** Opens a page and keeps what it sends, as [method, path, body]. */
async function open(route, api, options = {}) {
  const sent = [];
  const page = await app.open(route, { api, ...options });
  page.on('request', (request) => {
    const path = new URL(request.url()).pathname;
    if (request.method() !== 'GET' && path.startsWith('/api/v1')) sent.push([request.method(), path.replace('/api/v1', ''), request.postDataJSON()]);
  });
  return { page, sent, main: page.locator('main') };
}
const bar = (page) => page.getByRole('region', { name: 'Unsaved changes' });
const project = { name: 'demo', agent_type: 'codex', work_dir: '/w', agent_mode: 'suggest', platforms: [{ type: 'line', connected: true }], platform_configs: [{ type: 'line', allow_from: 'U1' }], settings: { admin_from: 'U1' } };
const chat = (id, name, updated) => ({ id, name, session_key: 'slack:C1:U1', platform: 'slack', updated_at: updated });

test('the save bar of Settings shows up with a change, and Discard takes the change back', async () => {
  const { page, sent, main } = await open('/settings', { '/settings': { language: 'en', idle_timeout_mins: 5 } });
  const minutes = main.getByRole('spinbutton', { name: /Idle timeout/ });
  assert.equal(await bar(page).count(), 0);
  await minutes.fill('7');
  await bar(page).getByRole('button', { name: 'Discard' }).click();
  assert.equal(await minutes.inputValue(), '5');
  assert.equal(await bar(page).count(), 0);
  // Back to the saved value by hand is no change either.
  await minutes.fill('7');
  await minutes.fill('5');
  assert.equal(await bar(page).count(), 0);
  assert.deepEqual(sent, []);
  await page.context().close();
});

test('Settings are saved, and a failure keeps what was entered', async () => {
  let saved = { language: 'en', idle_timeout_mins: 5 };
  let works = false;
  const { page, main } = await open('/settings', {
    '/settings': (method) => {
      if (method === 'GET') return saved;
      if (!works) return refusal(500, 'disk full');
      saved = { ...saved, idle_timeout_mins: 7 };
      return saved;
    },
  });
  const minutes = main.getByRole('spinbutton', { name: /Idle timeout/ });
  await minutes.fill('7');
  await bar(page).getByRole('button', { name: 'Save' }).click();
  await page.getByRole('status').getByText("This couldn't be saved").waitFor();
  assert.equal(await minutes.inputValue(), '7');
  works = true;
  await bar(page).getByRole('button', { name: 'Save' }).click();
  await bar(page).waitFor({ state: 'detached' });
  assert.equal(await minutes.inputValue(), '7');
  await page.context().close();
});

for (const initial of [undefined, false, true]) {
  test(`Commentary messages loads ${initial}, saves both values and refreshes`, async () => {
    let saved = { language: 'en', thinking_messages: false, ...(initial === undefined ? {} : { commentary_messages: initial }) };
    const prepare = (page) => page.route('**/api/v1/settings', (route) => {
      if (route.request().method() === 'PATCH') saved = { ...saved, ...route.request().postDataJSON() };
      return route.fulfill({ json: { ok: true, data: saved } });
    });
    const { page, sent, main } = await open('/settings', {}, { prepare });
    const toggle = main.getByRole('switch', { name: /Commentary messages/ });
    const expected = initial ?? false;
    assert.equal(await toggle.getAttribute('aria-checked'), String(expected));
    await toggle.click();
    await bar(page).getByRole('button', { name: 'Save' }).click();
    await page.getByRole('status').getByText('Saved').waitFor();
    assert.equal(sent.at(-1)[2].commentary_messages, !expected);
    assert.equal(sent.at(-1)[2].thinking_messages, false);
    assert.equal(await toggle.getAttribute('aria-checked'), String(!expected));
    await page.reload();
    assert.equal(await main.getByRole('switch', { name: /Commentary messages/ }).getAttribute('aria-checked'), String(!expected));
    await main.getByRole('switch', { name: /Commentary messages/ }).click();
    await bar(page).getByRole('button', { name: 'Save' }).click();
    await page.getByRole('status').getByText('Saved').waitFor();
    assert.equal(sent.at(-1)[2].commentary_messages, expected);
    await page.context().close();
  });
}

/** Holds the PATCH requests of a page back until `release` is called. */
function holdSaves() {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  const prepare = (page) => page.route('**/api/v1/**', async (route) => {
    if (route.request().method() === 'PATCH') await held;
    await route.fallback();
  });
  return { prepare, release };
}

test('what is typed while Settings are being saved stays a change', async () => {
  let saved = { language: 'en', idle_timeout_mins: 5 };
  const { prepare, release } = holdSaves();
  const { page, sent, main } = await open('/settings', {
    '/settings': (method) => {
      if (method === 'PATCH') saved = { ...saved, idle_timeout_mins: 7 };
      return saved;
    },
  }, { prepare });
  const minutes = main.getByRole('spinbutton', { name: /Idle timeout/ });
  await minutes.fill('7');
  await bar(page).getByRole('button', { name: 'Save' }).click();
  await minutes.fill('9');
  release();
  await page.getByRole('status').getByText('Saved').waitFor();
  assert.equal(await minutes.inputValue(), '9');
  // Discard goes back to what was saved, not to what was there before.
  await bar(page).getByRole('button', { name: 'Discard' }).click();
  assert.equal(await minutes.inputValue(), '7');
  assert.equal(sent.length, 1);
  await page.context().close();
});

for (const [tab, field, key, first, second] of [
  ['Settings', 'Working directory', 'work_dir', '/a', '/b'],
  ['Workspaces', 'Base directory', 'workspace_base_dir', '/a', '/b'],
]) {
  test(`what is typed while the ${tab} of a project are being saved stays a change`, async () => {
    let current = { ...project, workspace_mode: 'multi-workspace', workspace_base_dir: '/w' };
    const { prepare, release } = holdSaves();
    const { page, main } = await open('/projects/demo', {
      '/projects/demo': (method) => {
        if (method === 'PATCH') current = { ...current, [key]: first };
        return current;
      },
    }, { prepare });
    await main.getByRole('tab', { name: tab }).click();
    const input = main.getByRole('textbox', { name: field });
    await input.fill(first);
    await bar(page).getByRole('button', { name: 'Save' }).click();
    await input.fill(second);
    release();
    await page.getByRole('status').getByText('Saved').waitFor();
    assert.equal(await input.inputValue(), second);
    await bar(page).getByRole('button', { name: 'Discard' }).click();
    assert.equal(await input.inputValue(), first);
    await page.context().close();
  });
}

test('when Settings were saved but could not be read again, the form keeps the new value', async () => {
  let readable = true;
  const { page, main } = await open('/settings', {
    '/settings': (method) => {
      if (method === 'PATCH') { readable = false; return {}; }
      return readable ? { idle_timeout_mins: 5 } : refusal(500, 'busy');
    },
  });
  const minutes = main.getByRole('spinbutton', { name: /Idle timeout/ });
  await minutes.fill('7');
  await bar(page).getByRole('button', { name: 'Save' }).click();
  await main.getByText(/may be out of date/).waitFor();
  assert.equal(await minutes.inputValue(), '7');
  await page.context().close();
});

test('the settings of a project keep a change while other tabs are open, and send all of them', async () => {
  const { page, sent, main } = await open('/projects/demo', { '/projects/demo': (method) => (method === 'GET' ? project : { restart_required: true }), '/agents': { agents: ['codex', 'claudecode'] } });
  await main.getByRole('tab', { name: 'Settings' }).click();
  await main.getByRole('textbox', { name: 'Allowed on LINE' }).fill('U1, U2');
  await main.getByRole('switch', { name: 'Folder in the footer' }).click();
  await main.getByRole('tab', { name: 'Overview' }).click();
  await main.getByRole('tab', { name: 'Settings' }).click();
  assert.equal(await main.getByRole('textbox', { name: 'Allowed on LINE' }).inputValue(), 'U1, U2');
  await bar(page).getByRole('button', { name: 'Save' }).click();
  await page.getByRole('alertdialog', { name: 'Restart required' }).waitFor();
  assert.equal(sent[0][1], '/projects/demo');
  const body = sent[0][2];
  assert.deepEqual(body.platform_allow_from, { line: 'U1, U2' });
  assert.equal(body.show_workdir_indicator, false);
  assert.equal(body.admin_from, 'U1');
  assert.equal(body.agent_type, undefined, 'an agent that stays the same is not sent');
  await page.context().close();
});

test('the chats of all projects are in one list, and the filter stays in the address', async () => {
  const { page, main } = await open('/chats', {
    '/projects': { projects: [{ name: 'webshop', agent_type: 'codex' }, { name: 'docs', agent_type: 'codex' }] },
    '/projects/webshop/sessions': { sessions: [chat('a', 'Oldest', '2026-01-01T00:00:00Z'), chat('b', 'Newest', '2026-01-03T00:00:00Z')] },
    '/projects/docs/sessions': { sessions: [chat('c', 'Middle', '2026-01-02T00:00:00Z')] },
  });
  const names = async () => (await main.getByRole('listitem').getByRole('link').allInnerTexts());
  assert.deepEqual(await names(), ['Newest', 'Middle', 'Oldest']);
  await main.getByRole('combobox', { name: 'Project' }).click();
  await page.getByRole('option', { name: 'docs' }).click();
  await main.getByRole('link', { name: 'Newest' }).waitFor({ state: 'detached' });
  assert.deepEqual(await names(), ['Middle']);
  assert.equal(new URL(page.url()).search, '?project=docs');
  await page.reload();
  await main.getByText('Middle').waitFor();
  assert.deepEqual(await names(), ['Middle']);

  await page.getByRole('button', { name: 'New chat' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'webshop' }).click();
  await page.waitForURL('**/chats/webshop');
  await page.context().close();
});

test('a project whose chats can\'t be read is named, and the others still show', async () => {
  const { page, main } = await open('/chats', {
    '/projects': { projects: [{ name: 'webshop' }, { name: 'docs' }] },
    '/projects/webshop/sessions': refusal(500, 'broken'),
    '/projects/docs/sessions': { sessions: [chat('c', 'Middle', '2026-01-02T00:00:00Z')] },
  });
  await main.getByText('Middle').waitFor();
  assert.equal(await main.getByText("The chats of webshop couldn't be loaded").count(), 1);
  await page.context().close();
});

test('a shared provider is added to a project with one click, and a used one offers no removal', async () => {
  const { page, sent, main } = await open('/projects/demo', {
    '/projects/demo': { ...project, provider_refs: ['relay'] },
    '/projects/demo/providers': { providers: [{ name: 'relay', active: true }, { name: 'own' }], active_provider: 'relay' },
    '/providers': { providers: [{ name: 'relay' }, { name: 'spare' }, { name: 'not for codex', agent_types: ['gemini'] }] },
  });
  await main.getByRole('tab', { name: 'Providers' }).click();
  await main.getByText('In use').waitFor();
  assert.equal(await page.getByRole('button', { name: 'More actions: relay' }).count(), 0);
  await main.getByRole('button', { name: 'Add provider' }).click();
  const dialog = page.getByRole('dialog', { name: 'Add provider' });
  assert.deepEqual(await dialog.getByRole('listitem').allInnerTexts(), ['spare']);
  await dialog.getByRole('button', { name: 'spare' }).click();
  await dialog.waitFor({ state: 'detached' });
  assert.deepEqual(sent[0][2], { provider_refs: ['relay', 'spare'] });
  await page.context().close();
});

test('shared providers that can\'t be read are an error with Retry, not a list where all are in use', async () => {
  let works = false;
  const { page, main } = await open('/projects/demo', {
    '/projects/demo': project,
    '/projects/demo/providers': { providers: [{ name: 'own' }] },
    '/providers': () => (works ? { providers: [{ name: 'spare' }] } : refusal(500, 'disk full')),
  });
  await main.getByRole('tab', { name: 'Providers' }).click();
  await main.getByText('own', { exact: true }).waitFor();
  await main.getByRole('button', { name: 'Add provider' }).click();
  const dialog = page.getByRole('dialog', { name: 'Add provider' });
  await dialog.getByRole('alert').getByText("This couldn't be loaded").waitFor();
  assert.equal(await dialog.getByText(/already/i).count(), 0);
  works = true;
  await dialog.getByRole('button', { name: 'Retry' }).click();
  await dialog.getByRole('button', { name: 'spare' }).waitFor();
  // Later failures keep the list and say that it may be old.
  works = false;
  await page.keyboard.press('Escape');
  await page.getByRole('button', { name: 'Refresh' }).click();
  await page.getByRole('status').getByText("This couldn't be loaded").waitFor();
  await main.getByRole('button', { name: 'Add provider' }).click();
  await dialog.getByRole('button', { name: 'spare' }).waitFor();
  await dialog.getByText(/may be out of date/).waitFor();
  await page.context().close();
});

test('removing a shared provider from a project asks first and says that it stays in Settings', async () => {
  const { page, sent, main } = await open('/projects/demo', {
    '/projects/demo': { ...project, provider_refs: ['relay'] },
    '/projects/demo/providers': { providers: [{ name: 'relay' }] },
    '/providers': { providers: [{ name: 'relay' }] },
  });
  await main.getByRole('tab', { name: 'Providers' }).click();
  await page.getByRole('button', { name: 'More actions: relay' }).click();
  await page.getByRole('menuitem', { name: 'Remove' }).click();
  const dialog = page.getByRole('alertdialog');
  await dialog.getByText(/It stays in Settings/).waitFor();
  assert.deepEqual(sent, []);
  await dialog.getByRole('button', { name: 'Remove' }).click();
  await dialog.waitFor({ state: 'detached' });
  // The other way, sending the list without it, leaves it in the running agent.
  assert.deepEqual(sent.map(([method, path]) => [method, path]), [['DELETE', '/projects/demo/providers/relay']]);
  await page.context().close();
});

test('the key of a provider is never shown, stays when nothing is typed, and can be removed', async () => {
  const { page, sent, main } = await open('/settings/providers', { '/providers': { providers: [{ name: 'relay', api_key_set: true, base_url: 'https://example.com', model: 'one' }] } });
  const dialog = page.getByRole('dialog', { name: 'Edit provider' });
  const save = async (change) => {
    await main.getByRole('button', { name: 'relay', exact: true }).click();
    await change?.();
    await dialog.getByRole('button', { name: 'Save', exact: true }).click();
    await dialog.waitFor({ state: 'detached' });
    return sent.at(-1)[2];
  };
  const kept = await save(async () => { assert.equal(await dialog.getByRole('textbox', { name: 'API key' }).inputValue(), ''); });
  const cleared = await save(() => dialog.getByRole('button', { name: 'Remove the saved key' }).click());
  assert.equal(cleared.api_key, '');
  assert.equal('api_key' in kept, false);
  await page.context().close();
});

test('an app that needs its keys typed in says which one is missing', async () => {
  const { page, sent, main } = await open('/projects/demo', { '/projects/demo': project });
  await main.getByRole('button', { name: 'Add chat app' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'Slack' }).click();
  await dialog.getByRole('button', { name: 'Add chat app' }).click();
  await dialog.getByRole('alert').getByText(/Bot Token/).waitFor();
  assert.deepEqual(sent, []);
  await page.context().close();
});

test('signing in asks only for the token, and a wrong one is explained', async () => {
  let right = false;
  const { page } = await open('/login', { '/status': () => (right ? { version: 'v1' } : refusal(401, 'unauthorized')) }, { storage: { cc_token: '' } });
  assert.equal(await page.getByLabel('Server URL').count(), 0);
  const token = page.getByLabel('API token');
  const connect = page.getByRole('button', { name: 'Connect' });
  assert.equal(await connect.isDisabled(), true);
  await token.fill('wrong');
  await connect.click();
  await page.getByText('Invalid or expired token').waitFor();
  right = true;
  await token.fill('right');
  await connect.click();
  await page.getByRole('heading', { level: 1, name: 'Home' }).waitFor();
  await page.context().close();
});
