import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const api = {
  '/projects': { projects: [{ name: 'demo' }] },
  '/projects/demo': { name: 'demo', agent_type: 'codex', settings: {}, platforms: [], workspace_mode: 'multi-workspace' },
};
const moving = { reducedMotion: 'no-preference' };
const tab = (page, name) => page.getByRole('tab', { name });

test('tabs work with the keyboard and name their content', async () => {
  const page = await app.open('/projects/demo', { api });
  assert.equal(await page.getByRole('tablist', { name: 'demo' }).count(), 1);
  await tab(page, 'Overview').focus();
  for (const [key, name] of [['ArrowRight', 'Providers'], ['ArrowLeft', 'Overview'], ['ArrowLeft', 'Settings'], ['Home', 'Overview'], ['End', 'Settings']]) {
    await page.keyboard.press(key);
    await page.getByRole('tabpanel', { name }).waitFor();
    assert.equal(await tab(page, name).getAttribute('aria-selected'), 'true');
    assert.equal(await page.evaluate(() => document.activeElement.innerText), name);
    assert.equal(await page.locator('[role=tab][tabindex="0"]').count(), 1);
  }
  await page.context().close();
});

test('on a phone the row of tabs scrolls by itself and shows the selected one', async () => {
  const page = await app.open('/projects/demo', { ...phone, api });
  await tab(page, 'Overview').focus();
  await page.keyboard.press('End');
  await page.getByRole('tabpanel', { name: 'Settings' }).waitFor();
  const box = await tab(page, 'Settings').boundingBox();
  assert.ok(box.x >= 0 && box.x + box.width <= 390, JSON.stringify(box));
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 390);
  await page.context().close();
});

// Clicks, and returns the marker's animations at that moment.
const slides = (target) => target.evaluate((node) => {
  let found = [];
  const { animate } = Element.prototype;
  Element.prototype.animate = function (...args) { found.push(args[0][0].transform); return animate.apply(this, args); };
  node.click();
  return new Promise((resolve) => setTimeout(() => { Element.prototype.animate = animate; resolve(found); }, 80));
});

test('the marker slides to the selected tab or place, once and from the old one', async () => {
  const page = await app.open('/projects/demo', { ...moving, api });
  for (const target of [tab(page, 'Settings'), page.getByRole('navigation').getByRole('link', { name: 'Home' })]) {
    const found = await slides(target);
    assert.equal(found.length, 1, JSON.stringify(found));
    assert.doesNotMatch(found[0], /translate\(0px, 0px\)/);
  }
  await page.context().close();
});

test('nothing slides, hops or turns for people who don\'t want motion', async () => {
  const page = await app.open('/projects/demo', { api });
  await tab(page, 'Overview').waitFor();
  assert.deepEqual(await slides(tab(page, 'Settings')), []);
  await page.getByRole('button', { name: 'Refresh' }).click();
  await page.waitForTimeout(100);
  assert.equal(await page.evaluate(() => document.getAnimations().filter((a) => a.playState === 'running').length), 0);
  await page.context().close();
});

test('the refresh arrow finishes its turn and then stops', async () => {
  const page = await app.open('/', { ...moving, api });
  await page.getByRole('button', { name: 'Refresh' }).click();
  const arrow = page.locator('button[aria-label=Refresh] svg');
  assert.match(await arrow.getAttribute('class'), /animate-spin/);
  await page.waitForFunction(() => !document.querySelector('button[aria-label=Refresh] svg').classList.contains('animate-spin'));
  await page.context().close();
});

test('the marker stops sliding when motion is turned off while it moves', async () => {
  const page = await app.open('/projects/demo', { ...moving, api });
  await tab(page, 'Overview').waitFor();
  // Slow enough to still be on its way when the setting changes.
  await page.evaluate(() => {
    const { animate } = Element.prototype;
    Element.prototype.animate = function (frames, options) { return animate.call(this, frames, { ...options, duration: 60_000 }); };
  });
  const running = () => page.evaluate(() => document.getAnimations().filter((a) => !(a instanceof CSSAnimation) && !(a instanceof CSSTransition)).length);
  await tab(page, 'Settings').click();
  await page.waitForTimeout(100);
  assert.equal(await running(), 1);
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.waitForTimeout(100);
  assert.equal(await running(), 0);
  await page.context().close();
});

for (const [what, route, row] of [
  ['tabs of a project', '/projects/demo', (page) => page.getByRole('tablist')],
  ['sections of Settings', '/settings/skills', (page) => page.getByRole('navigation', { name: 'Settings sections' })],
]) {
  test(`the selected one of the ${what} stays in sight when the window gets narrower`, async () => {
    const page = await app.open(route, { api });
    if (route === '/projects/demo') await tab(page, 'Settings').click();
    else await page.locator('main nav [aria-current=page]').focus();
    const chosen = row(page).locator('[aria-selected=true], [aria-current=page]');
    for (const width of [390, 240, 1280, 260]) {
      await page.setViewportSize({ width, height: 800 });
      await page.waitForTimeout(150);
      const [outer, inner] = [await row(page).boundingBox(), await chosen.boundingBox()];
      assert.ok(inner.x >= outer.x - 1 && inner.x + inner.width <= outer.x + outer.width + 1, `${width}: ${JSON.stringify([outer, inner])}`);
      assert.equal(await chosen.evaluate((node) => node === document.activeElement), true, 'the focus moved');
    }
    // A field keeps the focus.
    await page.locator('body').evaluate((node) => { const field = node.appendChild(document.createElement('input')); field.id = 'other'; field.focus(); });
    await page.setViewportSize({ width: 390, height: 800 });
    await page.waitForTimeout(150);
    assert.equal(await page.evaluate(() => document.activeElement.id), 'other');
    await page.context().close();
  });
}

test('with motion on, a dialog, a menu and a list end up in their place', async () => {
  const jobs = [{ id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true }];
  const page = await app.open('/schedule', { ...moving, api: { ...api, '/cron': { jobs } } });
  const settled = async (locator) => {
    await locator.waitFor();
    await locator.evaluate((node) => Promise.all(node.getAnimations({ subtree: true }).map((a) => a.finished)));
    return locator.evaluate((node) => { const { left, top, right, bottom } = node.getBoundingClientRect(); return { left, top, right, bottom, opacity: getComputedStyle(node).opacity, transform: getComputedStyle(node).transform }; });
  };
  const inside = (box) => box.left >= 0 && box.top >= 0 && box.right <= 1280 && box.bottom <= 800 && box.opacity === '1' && box.transform === 'none';

  const button = page.getByRole('button', { name: 'More actions: Morning' });
  await button.click();
  const menu = await settled(page.getByRole('menu'));
  assert.ok(inside(menu), JSON.stringify(menu));
  assert.ok(Math.abs(menu.top - (await button.boundingBox()).y) < 60, 'the menu is beside its button');
  await page.keyboard.press('Escape');

  await page.getByRole('button', { name: 'Add job' }).click();
  const dialog = await settled(page.getByRole('dialog'));
  assert.ok(inside(dialog), JSON.stringify(dialog));
  assert.ok(Math.abs(dialog.left + dialog.right - 1280) <= 16, 'the dialog is in the middle');

  const project = page.getByRole('combobox', { name: 'Project' });
  await project.click();
  const list = await settled(page.getByRole('listbox').filter({ visible: true }));
  const field = await project.boundingBox();
  assert.ok(inside(list), JSON.stringify(list));
  assert.ok(Math.abs(list.left - field.x) <= 1, 'the list lines up with its field');
  await page.context().close();
});
