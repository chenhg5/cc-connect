import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from './testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const session = { id: 's1', name: 'Fix it', session_key: 'bridge:web-admin:demo', active: true, updated_at: '2026-01-01T00:00:00Z' };
const provider = { name: 'relay', base_url: 'https://example.com', model: 'one', models: [{ model: 'one' }, { model: 'two' }] };
const api = {
  '/status': { bridge: { enabled: true, listening: true, port: 1, path: '/bridge/ws', token: 'test' } },
  '/projects': { projects: [{ name: 'demo', agent_type: 'codex', platforms: ['line'], sessions_count: 1 }] },
  '/projects/demo': {
    name: 'demo', agent_type: 'codex', sessions_count: 1, settings: {}, workspace_mode: 'multi-workspace', workspace_base_dir: '/w',
    platforms: [{ type: 'line', connected: true }, { type: 'qq', connected: false }],
  },
  '/projects/demo/providers': { providers: [{ name: 'relay' }, { name: 'own' }, { name: 'used', active: true }], active_provider: 'used' },
  '/projects/demo/workspaces': { bindings: [{ channel_key: 'slack:C1', channel_name: 'general', workspace: '/w/a' }], suggestions: [] },
  '/projects/demo/sessions': { sessions: [session] },
  '/projects/demo/sessions/s1': { ...session, history: [{ role: 'user', content: 'Hi' }, { role: 'assistant', content: '```js\nlet a;\n```' }] },
  '/providers': { providers: [provider] },
  '/cron': { jobs: [{ id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true }, { id: 'j2', project: 'demo', cron_expr: '0 9 * * *', exec: 'ls', enabled: false }] },
};

// Clicks the first match, whether or not it only shows on hover.
const click = (page, role, name) => page.getByRole(role, { name }).first().click();

const places = {
  '/': {},
  '/projects': { 'new project': (p) => click(p, 'button', 'Add project') },
  '/projects/demo': {
    'chat app picker': (p) => click(p, 'button', 'Add chat app'),
    'chat app form': (p) => click(p, 'button', 'Slack'),
    providers: async (p) => { await p.keyboard.press('Escape'); await p.locator('main').getByRole('tab', { name: 'Providers' }).click(); },
    'provider form': async (p) => { await click(p, 'button', 'Add provider'); await click(p, 'radio', 'A new one'); },
    workspaces: async (p) => { await p.keyboard.press('Escape'); await p.locator('main').getByRole('tab', { name: 'Workspaces' }).click(); },
    heartbeat: (p) => p.locator('main').getByRole('tab', { name: 'Heartbeat' }).click(),
    settings: (p) => p.locator('main').getByRole('tab', { name: 'Settings' }).click(),
  },
  '/settings/providers': { 'edit form': (p) => p.locator('main').getByRole('button', { name: 'relay', exact: true }).click() },
  '/settings/skills': {},
  '/chats': { 'project list': (p) => click(p, 'button', 'New chat') },
  '/chats/demo': {
    'command list': (p) => click(p, 'button', 'Commands'),
    'command result': async (p) => {
      await p.keyboard.press('Escape');
      await p.getByRole('textbox', { name: 'Message' }).fill('/model');
      await p.keyboard.press('Enter');
      await p.getByText('Pick a model').waitFor();
    },
  },
  '/schedule': { 'job actions': (p) => click(p, 'button', 'More actions: Morning'), 'job form': async (p) => { await p.keyboard.press('Escape'); await click(p, 'button', 'Add job'); }, 'time picker': (p) => click(p, 'button', 'Pick a time') },
  '/settings': { 'configuration file': (p) => click(p, 'button', 'View'), 'language list': async (p) => { await p.keyboard.press('Escape'); await click(p, 'combobox', 'Interface language'); } },
  '/no/such/page': {},
};

const devices = {
  desktop: {},
  phone: { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true },
};

async function check(page, where) {
  await page.waitForTimeout(100);
  // The browser works out the names here, the way a screen reader gets them.
  const tree = await page.locator('body').ariaSnapshot();
  const unnamed = tree.split('\n').filter((line) => /^\s*- (button|link|switch|checkbox|combobox|menuitem|textbox|spinbutton)(?! ")/.test(line));
  assert.deepEqual(unnamed, [], `${where} has controls without a name in:\n${tree}`);
  const exposed = await page.locator('svg:not([aria-hidden="true"])').evaluateAll((nodes) => nodes.map((n) => n.parentElement.outerHTML.slice(0, 120)));
  assert.deepEqual(exposed, [], `${where} has icons that screen readers can see`);
}

for (const [device, options] of Object.entries(devices)) {
  test(`every control has a name and every icon is hidden on a ${device}`, async () => {
    for (const [route, states] of Object.entries(places)) {
      const page = await app.open(route, {
        ...options,
        api,
        waitUntil: 'load',
        prepare: (p) => p.routeWebSocket(/\/bridge\//, (ws) => ws.onMessage((raw) => {
          const message = JSON.parse(raw);
          if (message.type === 'register') ws.send(JSON.stringify({ type: 'register_ack', ok: true }));
          if (message.type === 'message') {
            ws.send(JSON.stringify({ type: 'reply', session_key: message.session_key, reply_ctx: '', content: 'Pick a model' }));
          }
        })),
      });
      await page.waitForLoadState('networkidle');
      await check(page, `${device} ${route}`);
      for (const [state, enter] of Object.entries(states)) {
        await enter(page);
        await check(page, `${device} ${route}, ${state}`);
      }
      await page.context().close();
    }
  });
}

test('logging out leads to a login page with names too', async () => {
  const page = await app.open('/settings', { api });
  await click(page, 'button', 'Log out');
  await page.waitForURL('**/login');
  await page.waitForFunction(() => document.title === 'CC-Connect');
  await check(page, 'the login page');
  await page.context().close();
});
