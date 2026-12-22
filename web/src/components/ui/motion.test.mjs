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
