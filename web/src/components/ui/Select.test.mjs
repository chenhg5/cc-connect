import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const list = (page) => page.locator('.popup:popover-open');
const projects = { projects: [{ name: 'demo', agent_type: 'codex', platforms: [], sessions_count: 0 }] };

async function openJobForm(options) {
  const page = await app.open('/cron', { api: { '/projects': projects, '/cron': { jobs: [] } }, ...options });
  await page.getByRole('button', { name: 'Add job' }).first().click();
  return page;
}

test('the keyboard opens, moves, chooses and cancels, and focus stays on the field', async () => {
  const page = await openJobForm();
  const mode = page.getByRole('combobox', { name: /mode/i });
  await mode.press('ArrowDown');
  await list(page).waitFor();
  await mode.press('ArrowDown');
  await mode.press('Enter');
  await list(page).waitFor({ state: 'hidden' });
  assert.equal(await mode.innerText(), 'bypassPermissions');
  await mode.press('ArrowDown');
  await list(page).waitFor();
  await mode.press('End');
  await mode.press('Escape');
  await list(page).waitFor({ state: 'hidden' });
  assert.equal(await mode.innerText(), 'bypassPermissions');
  assert.ok(await mode.evaluate((el) => el === document.activeElement));
  await page.context().close();
});

test('opening an empty field and leaving it with Tab chooses nothing', async () => {
  const page = await openJobForm();
  const project = page.getByRole('combobox', { name: 'Project', exact: true });
  const before = await project.innerText();
  await project.press('ArrowDown');
  await list(page).waitFor();
  await project.press('Tab');
  await list(page).waitFor({ state: 'hidden' });
  assert.equal(await project.innerText(), before);
  assert.notEqual(before, 'demo');
  await page.context().close();
});

for (const { name, options, width, height } of [
  { name: 'a short desktop window', width: 1000, height: 500 },
  { name: 'a very short desktop window', width: 1000, height: 320 },
  { name: 'a phone', width: 390, height: 844, options: { isMobile: true, hasTouch: true } },
  { name: 'a phone on its side', width: 667, height: 375, options: { isMobile: true, hasTouch: true } },
]) {
  test(`every list stays on screen in ${name}`, async () => {
    const page = await openJobForm({ viewport: { width, height }, ...options });
    const fields = page.getByRole('combobox');
    assert.ok(await fields.count() >= 4);
    for (let i = 0; i < await fields.count(); i++) {
      const field = fields.nth(i);
      // The form is taller than a short window. Put each field in the middle, where neither side fits a long list.
      await field.evaluate((el, middle) => {
        const dialog = el.closest('.max-w-xl');
        dialog.style.position = 'fixed';
        dialog.style.top = '0px';
        dialog.style.top = `${middle - el.getBoundingClientRect().top}px`;
      }, height / 2 - 16);
      await field.press('ArrowDown');
      await list(page).waitFor();
      const box = await list(page).boundingBox();
      const where = `list ${i}: ${JSON.stringify(box)}`;
      assert.ok(box.x >= 0 && box.x + box.width <= width, where);
      assert.ok(box.y >= 0 && box.y + box.height <= height, where);
      assert.ok(box.height >= 30, where);
      // The last option can still be reached.
      await field.press('End');
      const last = await list(page).getByRole('option').last().boundingBox();
      assert.ok(last.y >= box.y - 1 && last.y + last.height <= box.y + box.height + 1, `last option of ${where}`);
      await field.press('Escape');
      await list(page).waitFor({ state: 'hidden' });
    }
    await page.context().close();
  });
}
