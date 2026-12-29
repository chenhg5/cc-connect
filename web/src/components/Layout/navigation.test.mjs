import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const project = (name) => ({ name, agent_type: 'codex', platforms: [], sessions_count: 1 });
const session = (id, name) => ({ id, name, session_key: 'line:1', updated_at: '2020-03-07T12:00:00Z' });
const job = { id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true };
const api = {
  '/status': { version: 'v1.4.0' },
  '/projects': { projects: [project('webshop'), project('demo')] },
  '/projects/demo': { ...project('demo'), settings: {} },
  '/projects/webshop': { ...project('webshop'), settings: {} },
  '/projects/demo/sessions': { sessions: [session('s2', 'Newest'), session('s/1', 'Older')] },
  '/projects/demo/sessions/s2': { ...session('s2', 'Newest'), history: [{ role: 'user', content: 'From the newest' }] },
  '/projects/demo/sessions/s/1': { ...session('s/1', 'Older'), history: [{ role: 'user', content: 'From the older' }] },
  '/projects/webshop/sessions': refusal(500, 'broken'),
  '/cron': { jobs: [{ ...job, last_error: 'exit 1' }, { ...job, id: 'j2', enabled: false, last_error: 'exit 1' }] },
};

const nav = (page) => page.getByRole('navigation', { name: 'Main' });
const current = (page) => nav(page).locator('[aria-current=page]:visible');
const address = (page) => page.url().slice(app.url.length);

test('every old address leads to its new one, with the rest of the address', async () => {
  for (const [old, now] of Object.entries({
    '/chat': '/chats',
    '/chat/demo': '/chats/demo',
    '/chat/demo?session=s%2F1': '/chats/demo/s%2F1',
    '/cron': '/schedule',
    '/providers': '/settings/providers',
    '/skills': '/settings/skills',
    '/system': '/settings',
    '/chat?a=1&b=2#last': '/chats?a=1&b=2#last',
    '/chat/demo?view=history#last': '/chats/demo?view=history#last',
    '/chat/demo?session=s%2F1&view=history#last': '/chats/demo/s%2F1?view=history#last',
    '/chat/demo?view=a%26b&session=s2': '/chats/demo/s2?view=a%26b',
    '/cron?a=1#j1': '/schedule?a=1#j1',
    '/providers?a=1#x': '/settings/providers?a=1#x',
    '/skills?a=1#x': '/settings/skills?a=1#x',
    '/system?a=1#x': '/settings?a=1#x',
  })) {
    const page = await app.open(old, { api });
    assert.equal(address(page), now);
    await page.context().close();
  }
});

test('the address of a chat opens that chat', async () => {
  const page = await app.open('/chats/demo/s%2F1', { api });
  await page.getByText('From the older').waitFor();
  assert.equal(await page.title(), 'Older - CC-Connect');
  await page.context().close();
});

for (const [device, options] of Object.entries({ desktop: {}, phone })) {
  test(`the five places open from the navigation on a ${device}`, async () => {
    const page = await app.open('/', { ...options, api });
    assert.equal(await current(page).innerText(), 'Home');
    for (const [name, path] of [['Chats', '/chats'], ['Schedule', '/schedule'], ['Projects', '/projects'], ['Settings', '/settings'], ['Home', '/']]) {
      await nav(page).getByRole('link', { name }).click();
      await page.getByRole('heading', { level: 1, name }).waitFor();
      assert.equal(address(page), path);
      assert.equal(await page.title(), `${name} - CC-Connect`);
      assert.equal(await current(page).count(), 1);
      assert.match(await current(page).textContent(), new RegExp(name));
    }
    await page.context().close();
  });
}

test('the sidebar lists the projects by name, and each one opens afresh', async () => {
  const page = await app.open('/projects/demo', { api });
  const links = nav(page).getByRole('link', { name: /^(demo|webshop)/ });
  // The chats of webshop can't be read, so its time is left out.
  assert.deepEqual((await links.allInnerTexts()).map((text) => text.split('\n').filter(Boolean)), [['demo', 'Mar 7, 2020'], ['webshop']]);
  await page.getByText('Version 1.4.0').waitFor();

  await page.locator('main').getByRole('tab', { name: 'Settings' }).click();
  await page.getByRole('tab', { name: 'Overview' }).waitFor();
  await links.nth(1).click();
  await page.getByRole('heading', { level: 1, name: 'webshop' }).waitFor();
  await page.locator('main').getByRole('heading', { name: 'Chat apps' }).waitFor();
  await page.context().close();
});

test('failed jobs show in the navigation, and go away once they are fixed', async () => {
  let jobs = api['/cron'].jobs;
  const live = { ...api, '/cron': () => ({ jobs }), '/cron/j1': () => { jobs = [{ ...jobs[0], enabled: false }]; return jobs[0]; } };
  const page = await app.open('/schedule', { api: live });
  const failed = nav(page).getByText('1 failed');
  await failed.waitFor();
  await page.getByRole('switch', { name: 'Run Morning on schedule' }).first().click();
  await failed.waitFor({ state: 'detached' });
  await page.context().close();

  const small = await app.open('/', { ...phone, api });
  await nav(small).getByRole('link', { name: 'Schedule 1 failed' }).waitFor();
  await small.context().close();
});

test('a failed update of the navigation keeps what it shows', async () => {
  let down = false;
  const page = await app.open('/settings', {
    api: { ...api, '/projects': () => (down ? refusal(500, 'broken') : api['/projects']), '/cron': () => (down ? refusal(500, 'broken') : api['/cron']) },
  });
  await nav(page).getByText('1 failed').waitFor();
  down = true;
  const answer = page.waitForResponse('**/api/v1/projects');
  await page.getByRole('button', { name: 'Refresh' }).click();
  await answer;
  await page.locator('button[aria-busy]').waitFor({ state: 'detached' });
  assert.equal(await nav(page).getByRole('listitem').count(), 2);
  assert.equal(await nav(page).getByText('1 failed').count(), 1);
  await page.context().close();
});

test('Refresh stays busy until everything has loaded, and loads an open chat again', async () => {
  const history = [{ role: 'user', content: 'First' }];
  const page = await app.open('/chats/demo/s2', { api: { ...api, '/projects/demo/sessions/s2': () => ({ ...session('s2', 'Newest'), history }) } });
  await page.getByText('First').waitFor();
  history.push({ role: 'assistant', content: 'Second' });
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route('**/sessions/s2*', async (route) => { await held; await route.fallback(); });
  await page.getByRole('button', { name: 'Refresh' }).click();
  await page.waitForTimeout(600);
  assert.equal(await page.locator('button[aria-busy]').count(), 1);
  release();
  await page.getByText('Second').waitFor();
  await page.locator('button[aria-busy]').waitFor({ state: 'detached' });
  await page.context().close();
});

test('an open chat has the whole phone, with a way back', async () => {
  const page = await app.open('/chats/demo', { ...phone, api });
  assert.equal(await nav(page).filter({ visible: true }).count(), 0);
  await page.getByRole('link', { name: 'Back' }).click();
  assert.equal(address(page), '/chats');
  await nav(page).filter({ visible: true }).waitFor();
  await page.context().close();
});

test('the sections of Settings are links that stay in place, on a phone too', async () => {
  const page = await app.open('/settings', { ...phone, api });
  const sections = page.getByRole('navigation', { name: 'Settings sections' });
  for (const [name, path] of [['Model providers', '/settings/providers'], ['Skills', '/settings/skills'], ['General', '/settings']]) {
    await sections.getByRole('link', { name }).click();
    await sections.locator('[aria-current=page]').getByText(name).waitFor();
    assert.equal(address(page), path);
    await page.waitForFunction((title) => document.title === title, `${name === 'General' ? 'Settings' : name} - CC-Connect`);
    assert.equal(await page.getByRole('heading', { level: 1 }).innerText(), 'Settings');
  }
  await page.context().close();
});

test('the first Tab offers a way past the navigation', async () => {
  const page = await app.open('/', { api });
  await page.keyboard.press('Tab');
  const skip = page.getByRole('link', { name: 'Skip to content' });
  assert.ok((await skip.boundingBox()).y >= 0);
  await page.keyboard.press('Enter');
  assert.equal(await page.evaluate(() => document.activeElement.id), 'content');
  await page.context().close();
});

test('opening a page moves the focus to its title, also with Back and Forward', async () => {
  const page = await app.open('/', { api });
  const focused = () => page.evaluate(() => `${document.activeElement.tagName} ${document.activeElement.innerText}`);
  const title = (name) => page.waitForFunction((text) => document.activeElement.tagName === 'H1' && document.activeElement.innerText === text, name);
  assert.match(await focused(), /^BODY/);

  await nav(page).getByRole('link', { name: 'Settings' }).focus();
  await page.keyboard.press('Enter');
  await title('Settings');
  await page.keyboard.press('Tab');
  assert.equal(await page.evaluate(() => document.activeElement.getAttribute('aria-label')), 'Refresh');
  // Refreshing is not opening.
  await page.keyboard.press('Enter');
  await page.locator('button[aria-busy]').waitFor();
  await page.locator('button[aria-busy]').waitFor({ state: 'detached' });
  assert.equal(await page.evaluate(() => document.activeElement.getAttribute('aria-label')), 'Refresh');

  // A section of Settings opens under the row of links, where the focus stays.
  await page.getByRole('link', { name: 'Model providers' }).click();
  await page.waitForFunction(() => document.title === 'Model providers - CC-Connect');
  assert.equal(await focused(), 'A Model providers');
  await nav(page).getByRole('link', { name: 'Projects', exact: true }).click();
  await title('Projects');
  await page.goBack();
  await title('Settings');
  await page.goForward();
  await title('Projects');
  await nav(page).getByRole('link', { name: 'webshop' }).click();
  await title('webshop');
  await nav(page).getByRole('link', { name: 'demo' }).click();
  await title('demo');
  await page.locator('main').getByRole('tab', { name: 'Settings' }).click();
  assert.equal(await focused(), 'BUTTON Settings');
  await page.context().close();
});

test('the buttons beside a title take a tap in at least 44 by 44 pixels on a phone', async () => {
  for (const [route, name] of [['/schedule', 'Add job'], ['/projects', 'Add project'], ['/schedule', 'Refresh'], ['/chats/demo', 'Back']]) {
    const page = await app.open(route, { ...phone, api });
    const target = page.locator('main').getByRole(name === 'Back' ? 'link' : 'button', { name });
    const box = await target.boundingBox();
    const [x, y] = [box.x + box.width / 2, box.y + box.height / 2];
    for (const [dx, dy] of [[0, -21.5], [0, 21.5], [-21.5, 0], [21.5, 0]]) {
      const hit = await target.evaluate((n, [a, b]) => n.contains(document.elementFromPoint(a, b)), [x + dx, y + dy]);
      assert.ok(hit, `${name} at ${dx}, ${dy}`);
    }
    await page.context().close();
  }
});

test('theme and language are chosen in Settings and stay', async () => {
  const page = await app.open('/settings', { api, colorScheme: 'light' });
  await page.getByRole('combobox', { name: 'Theme' }).click();
  await page.getByRole('option', { name: 'Dark' }).click();
  assert.ok(await page.evaluate(() => document.documentElement.classList.contains('dark')));
  await page.getByRole('combobox', { name: 'Interface language' }).click();
  await page.getByRole('option', { name: 'Español' }).click();
  await page.getByRole('heading', { level: 1, name: 'Ajustes' }).waitFor();
  assert.deepEqual(
    await page.evaluate(() => [document.documentElement.lang, localStorage.cc_lang, localStorage.cc_theme]),
    ['es', 'es', 'dark'],
  );
  await page.context().close();
});

test('nothing in the tab bar is cut off, in any language', async () => {
  for (const lang of ['en', 'zh', 'zh-TW', 'ja', 'ko', 'es', 'ru']) {
    const page = await app.open('/', { ...phone, viewport: { width: 360, height: 740 }, api, storage: { cc_lang: lang } });
    const cut = await page.locator('nav:visible .truncate').evaluateAll((labels) => labels.filter((l) => l.scrollWidth > l.clientWidth).map((l) => l.textContent));
    assert.deepEqual(cut, [], lang);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 360, lang);
    await page.context().close();
  }
});

test('the sidebar lists the latest chats of the open project only', async () => {
  const many = [1, 2, 3, 4].map((n) => ({ ...session(`c${n}`, `Chat ${n}`), updated_at: `2020-03-0${n}T12:00:00Z` }));
  const page = await app.open('/projects/webshop', { api: {
    ...api,
    '/projects/demo/sessions': { sessions: many },
    '/projects/demo/sessions/c3': { ...many[2], history: [{ role: 'user', content: 'From the third' }] },
  } });
  const chats = nav(page).getByRole('link', { name: /^Chat \d$/ });
  await nav(page).getByRole('link', { name: /^webshop/ }).waitFor();
  assert.equal(await chats.count(), 0);

  await nav(page).getByRole('link', { name: /^demo/ }).click();
  await chats.first().waitFor();
  assert.deepEqual(await chats.allInnerTexts(), ['Chat 4', 'Chat 3', 'Chat 2']);

  await chats.nth(1).click();
  await page.getByText('From the third').waitFor();
  assert.equal(address(page), '/chats/demo/c3');
  assert.deepEqual(await nav(page).locator('[aria-current=true]').allInnerTexts(), ['Chat 3']);
  await page.context().close();
});

test('the sidebar says whether the server works', async () => {
  const problem = { name: 'line', reason: 'token expired', since: '2020-03-07T12:00:00Z' };
  for (const [status, text] of [
    [{ version: 'v1.4.0', uptime_seconds: 7200 }, 'Running for 2 hours'],
    [{ version: 'v1.4.0', uptime_seconds: 7200, degraded_platforms: [problem, problem] }, '1 app has a problem'],
    [refusal(500, 'broken'), "Can't reach the server"],
  ]) {
    const page = await app.open('/schedule', { api: { ...api, '/status': status } });
    await page.getByRole('complementary').getByText(text, { exact: true }).waitFor();
    await page.context().close();
  }
});
