// Every page is measured against the same rules: one column, one title, one height for buttons, fields and rows.
import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, smallTargets, startApp } from './testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const now = '2026-01-01T00:00:00Z';
const session = { id: 's1', name: 'Fix it', session_key: 'slack:C1:U1', platform: 'slack', active: true, updated_at: now, last_message: { role: 'user', content: 'Hi', timestamp: now } };
const api = {
  '/status': { version: 'v1', uptime_seconds: 60, connected_platforms: ['line'], projects_count: 1 },
  '/settings': { language: 'en', idle_timeout_mins: 5 },
  '/projects': { projects: [{ name: 'demo', agent_type: 'codex', platforms: ['line'], sessions_count: 1 }] },
  '/projects/demo': { name: 'demo', agent_type: 'codex', work_dir: '/w', sessions_count: 1, settings: {}, workspace_mode: 'multi-workspace', platforms: [{ type: 'line', connected: true }] },
  '/projects/demo/heartbeat': { enabled: true, interval_mins: 5, run_count: 1, error_count: 0, skipped_busy: 0 },
  '/projects/demo/providers': { providers: [{ name: 'relay', model: 'one' }, { name: 'used', active: true }], active_provider: 'used' },
  '/projects/demo/workspaces': { bindings: [{ channel_key: 'slack:C1', channel_name: 'general', workspace: '/w/a' }], suggestions: ['/w/b'] },
  '/projects/demo/sessions': { sessions: [session] },
  '/providers': { providers: [{ name: 'relay', base_url: 'https://example.com', model: 'one' }] },
  '/providers/presets': { providers: [{ name: 'kimi', description: 'A service', invite_url: 'https://example.com', agents: { codex: {} } }] },
  '/skills': { projects: [{ project: 'demo', agent_type: 'codex', skills: [{ name: 'review', description: 'Reviews', source: '/s' }] }] },
  '/skills/presets': { skills: [{ name: 'pdf', description: 'Reads', url: 'https://example.com' }] },
  '/cron': { jobs: [{ id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true, last_run: now, last_error: 'Broken' }] },
};
const pages = [
  '/', '/chats', '/schedule', '/projects', '/projects/demo', '/projects/demo Providers', '/projects/demo Heartbeat',
  '/projects/demo Workspaces', '/projects/demo Settings', '/settings', '/settings/providers', '/settings/skills', '/no/such/page',
];

const measure = (page) => page.evaluate(() => {
  const main = document.querySelector('main');
  const visible = (node) => node.getClientRects().length > 0;
  const all = (selector) => [...main.querySelectorAll(selector)].filter(visible);
  const box = (node) => { const { left, right, height } = node.getBoundingClientRect(); return { left: Math.round(left), right: Math.round(right), height: Math.round(height) }; };
  const type = (node) => { const { fontSize, lineHeight, fontWeight } = getComputedStyle(node); return `${fontSize}/${lineHeight} ${fontWeight}`; };
  const values = (list) => [...new Set(list)].sort();
  const words = (node) => node.innerText.trim().replace(/\s+/g, ' ');
  // Buttons with a border: those that look like one.
  const buttons = all('button:not([role]), a').filter((node) => getComputedStyle(node).borderTopWidth === '1px' && words(node));
  const title = main.querySelector('h1');
  const { left, right } = box(title.closest('header'));
  return {
    left, right,
    title: type(title), titleTop: Math.round(title.getBoundingClientRect().top),
    outside: all('section, ul, [role=tablist], nav').map(box).filter((b) => b.left !== left || b.right !== right),
    sections: values(all('h2').map(type)),
    buttonHeights: values(buttons.map((node) => box(node).height)),
    buttonType: values(buttons.map(type)),
    iconAndWords: buttons.filter((node) => node.querySelector('svg')).map(words),
    fieldHeights: values(all('input:not([type=checkbox]), [role=combobox]').map((node) => box(node).height)),
    rowHeights: all('ul > li').map((node) => box(node).height),
    primary: buttons.filter((node) => node.classList.contains('bg-accent')).length,
    fontSizes: values(all('*').filter((node) => [...node.childNodes].some((n) => n.nodeType === 3 && n.data.trim())).map((node) => getComputedStyle(node).fontSize)),
    sideways: document.documentElement.scrollWidth - innerWidth,
  };
});

const devices = {
  'a wide window': [{ viewport: { width: 1600, height: 900 } }, { width: 840, fields: 32, buttons: [28, 32], sizes: ['12px', '13px', '14px', '22px'] }],
  'a small window': [{ viewport: { width: 1024, height: 768 } }, { width: 698, fields: 32, buttons: [28, 32], sizes: ['12px', '13px', '14px', '22px'] }],
  'a phone': [{ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true }, { width: 358, fields: 44, buttons: [36], sizes: ['12px', '13px', '14px', '16px', '22px'] }],
};

for (const [device, [options, rules]] of Object.entries(devices)) {
  test(`every page follows the same rules in ${device}`, async (t) => {
    const found = [];
    for (const place of pages) {
      const [route, tab] = place.split(' ');
      const page = await app.open(route, { ...options, api });
      if (tab) {
        await page.getByRole('tab', { name: tab }).click();
        await page.waitForLoadState('networkidle');
      }
      await page.waitForTimeout(100);
      found.push([place, await measure(page)]);
      if (options.hasTouch) assert.deepEqual(await smallTargets(page.locator('body')), [], `${place}: too small to tap`);
      await page.context().close();
    }
    const [, first] = found[0];
    for (const [place, it] of found) {
      t.diagnostic(`${place}: ${it.right - it.left}px wide at ${it.left}, title ${it.title}, buttons ${it.buttonHeights}, fields ${it.fieldHeights}, rows ${it.rowHeights}`);
      assert.deepEqual([it.left, it.right, it.titleTop, it.title], [first.left, first.right, first.titleTop, first.title], `${place}: column and title`);
      assert.equal(it.right - it.left, rules.width, `${place}: width of the column`);
      assert.deepEqual(it.outside, [], `${place}: something is not as wide as the column`);
      assert.ok(it.sections.length <= 1 && it.sections.every((type) => type === '14px/20px 600'), `${place}: section titles ${it.sections}`);
      assert.ok(it.buttonHeights.every((height) => rules.buttons.includes(height)), `${place}: button heights ${it.buttonHeights}`);
      assert.deepEqual(it.iconAndWords, [], `${place}: buttons with an icon and words`);
      assert.ok(it.primary <= 1, `${place}: more than one main button`);
      assert.ok(it.fieldHeights.every((height) => height === rules.fields), `${place}: field heights ${it.fieldHeights}`);
      assert.ok(it.rowHeights.every((height) => height >= 44), `${place}: row heights ${it.rowHeights}`);
      assert.deepEqual(it.fontSizes.filter((size) => !rules.sizes.includes(size)), [], `${place}: font sizes`);
      assert.equal(it.sideways, 0, `${place} scrolls sideways`);
    }
  });
}

test('on a phone, dialogs, messages and errors have nothing that is too small to tap', async () => {
  const phone = devices['a phone'][0];
  const broken = refusal(500, 'disk full');
  // A form with a choice, a time picker and dropdowns.
  let page = await app.open('/schedule', { ...phone, api });
  await page.getByRole('button', { name: 'Add job' }).click();
  const form = page.getByRole('dialog', { name: 'Add job' });
  await form.getByRole('button', { name: 'Pick a time' }).waitFor();
  assert.deepEqual(await smallTargets(form), []);
  await page.context().close();

  // An error in place of the content, with its details open.
  page = await app.open('/settings', { ...phone, api: { ...api, '/settings': broken } });
  const alert = page.locator('main').getByRole('alert');
  assert.deepEqual(await smallTargets(alert), []);
  await alert.getByText('Details').click();
  assert.deepEqual(await smallTargets(alert), []);
  await page.context().close();

  // A message at the bottom of the window.
  page = await app.open('/schedule', { ...phone, api: { ...api, '/cron/j1': broken } });
  await page.getByRole('switch').first().click();
  const message = page.locator('.toaster');
  await message.getByText('Details').waitFor();
  assert.deepEqual(await smallTargets(message), []);
  await page.context().close();
});
