import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const api = { '/cron': { jobs: [{ id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true }] } };
const focused = (page) => page.evaluate(() => document.activeElement.innerText || document.activeElement.getAttribute('aria-label'));

test('the keyboard opens the menu, moves through it and gets the focus back', async () => {
  const page = await app.open('/schedule', { api });
  const button = page.getByRole('button', { name: 'More actions: Morning' });
  await button.focus();
  await page.keyboard.press('Enter');
  await page.waitForFunction(() => document.activeElement.innerText === 'Edit');
  assert.equal(await button.getAttribute('aria-expanded'), 'true');
  for (const [key, item] of [['ArrowDown', 'Delete'], ['ArrowDown', 'Edit'], ['ArrowUp', 'Delete'], ['Home', 'Edit'], ['End', 'Delete'], ['e', 'Edit']]) {
    await page.keyboard.press(key);
    assert.equal(await focused(page), item, key);
  }
  for (const key of ['Escape', 'Tab']) {
    await button.focus();
    await page.keyboard.press('ArrowUp');
    assert.equal(await focused(page), 'Delete');
    await page.keyboard.press(key);
    await page.getByRole('menuitem').first().waitFor({ state: 'hidden' });
    if (key === 'Escape') assert.equal(await focused(page), 'More actions: Morning');
  }
  await page.context().close();
});

test('the menu lines up with its button on a desktop', async () => {
  const page = await app.open('/schedule', { api });
  const button = page.getByRole('button', { name: 'More actions: Morning' });
  await button.click();
  await page.getByRole('menuitem', { name: 'Edit' }).waitFor();
  assert.equal(await page.getByRole('menuitem', { name: 'Run now' }).count(), 0);
  const [a, b] = [await button.boundingBox(), await page.getByRole('menu').boundingBox()];
  assert.ok(Math.abs(a.x + a.width - b.x - b.width) <= 1 && b.y >= a.y + a.height, JSON.stringify([a, b]));
  // The button closes it again.
  await button.click();
  await page.getByRole('menu').waitFor({ state: 'hidden' });
  await page.context().close();
});

test('on a phone the menu is a sheet with every action', async () => {
  const page = await app.open('/schedule', { ...phone, api: { ...api, '/cron/j1/exec': {} } });
  await page.getByRole('button', { name: 'More actions: Morning' }).tap();
  const run = page.getByRole('menuitem', { name: 'Run now' });
  await run.waitFor();
  const box = await page.getByRole('menu').boundingBox();
  assert.ok(box.width > 360 && box.y + box.height > 820, JSON.stringify(box));
  await run.tap();
  await page.locator('main').getByText('Running').locator('visible=true').waitFor();
  assert.equal(await page.getByRole('dialog').count(), 0);
  await page.context().close();
});
