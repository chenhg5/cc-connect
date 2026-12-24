import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

/** Saves the settings with a clock that only the test moves. */
async function save() {
  const page = await app.open('/settings', { api: { '/settings': { language: 'en' } }, prepare: (p) => p.clock.install() });
  await page.getByRole('switch', { name: 'Thinking messages' }).click();
  await page.getByRole('button', { name: 'Save' }).click();
  const message = page.getByRole('status').getByText('Saved');
  await message.waitFor();
  return { page, message, close: page.getByRole('status').getByRole('button', { name: 'Close' }) };
}

test('a message goes away by itself', async () => {
  const { page, message } = await save();
  await page.mouse.move(5, 5);
  await page.clock.runFor(4000);
  assert.equal(await message.count(), 1);
  await page.clock.runFor(1500);
  await message.waitFor({ state: 'detached' });
  await page.context().close();
});

test('the keyboard reaches the close button, and the message waits while it is there', async () => {
  const { page, message, close } = await save();
  for (let i = 0; i < 10 && !(await close.evaluate((n) => n === document.activeElement)); i++) await page.keyboard.press('Tab');
  assert.equal(await close.evaluate((n) => n === document.activeElement), true);
  await page.clock.runFor(20_000);
  assert.equal(await message.count(), 1);
  await page.keyboard.press('Enter');
  await message.waitFor({ state: 'detached' });
  await page.context().close();
});
