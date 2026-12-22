import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const job = { id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true };
const jobs = {
  '/projects': { projects: [{ name: 'demo' }] },
  '/projects/demo/sessions': { sessions: [{ id: 's1', session_key: 'line:1', platform: 'line', user_name: 'Mia' }] },
  '/cron': { jobs: [job] },
};

/** Opens a page, runs `use` and fails when the browser shows a dialog of its own. */
async function on(route, options, use) {
  let native = 0;
  const page = await app.open(route, { ...options, prepare: (p) => p.on('dialog', (d) => { native++; return d.dismiss(); }) });
  await use(page);
  assert.equal(native, 0, 'the browser showed its own dialog');
  await page.context().close();
}

const openJobForm = async (page) => {
  await page.getByRole('button', { name: 'Add job' }).click();
  const dialog = page.getByRole('dialog', { name: 'Add job' });
  await dialog.waitFor();
  await dialog.evaluate((d) => Promise.all(d.getAnimations().map((a) => a.finished)));
  return dialog;
};
const isInside = (dialog) => dialog.evaluate((d) => d.contains(document.activeElement));

test('the focus starts in the first field, stays inside and returns to the opening button', async () => {
  await on('/schedule', { api: jobs }, async (page) => {
    const dialog = await openJobForm(page);
    assert.equal(await dialog.getByRole('textbox', { name: 'Name' }).evaluate((n) => n === document.activeElement), true);
    for (let i = 0; i < 30; i++) {
      await page.keyboard.press('Tab');
      // The browser's own toolbar may have its turn; the page reports the body as focused then.
      assert.equal(await isInside(dialog) || await page.evaluate(() => document.activeElement === document.body), true);
    }
    await page.keyboard.press('Escape');
    await dialog.waitFor({ state: 'detached' });
    assert.equal(await page.getByRole('button', { name: 'Add job' }).evaluate((n) => n === document.activeElement), true);
  });
});

test('in a low window the title and the buttons stay in view and the rest scrolls', async () => {
  for (const options of [{ viewport: { width: 1280, height: 420 } }, { ...phone, viewport: { width: 390, height: 500 } }]) {
    await on('/schedule', { api: jobs, ...options }, async (page) => {
      const dialog = await openJobForm(page);
      const height = options.viewport.height;
      const box = await dialog.boundingBox();
      assert.ok(box.y >= 0 && box.y + box.height <= height, `the dialog is ${box.height} px high at ${box.y}`);
      const body = dialog.locator('.modal-body');
      for (const top of [0, 10_000]) {
        await body.evaluate((n, y) => { n.scrollTop = y; }, top);
        for (const part of [dialog.getByRole('heading', { name: 'Add job' }), dialog.getByRole('button', { name: 'Add job' })]) {
          const b = await part.boundingBox();
          assert.ok(b.y >= box.y && b.y + b.height <= box.y + box.height, 'the title or a button has left the dialog');
        }
      }
      // The last field can be scrolled clear of the buttons.
      const last = await dialog.getByText('More options').boundingBox();
      const footer = await dialog.locator('.modal-footer').boundingBox();
      assert.ok(last.y + last.height <= footer.y);
    });
  }
});

test('on a phone it is a sheet at the bottom that does not open the keyboard', async () => {
  await on('/schedule', { api: jobs, ...phone }, async (page) => {
    const dialog = await openJobForm(page);
    const box = await dialog.boundingBox();
    assert.deepEqual([box.x, box.width, Math.round(box.y + box.height)], [0, 390, 844]);
    assert.equal(await dialog.evaluate((d) => d === document.activeElement), true);
  });
});

test('Escape closes an open dropdown first', async () => {
  await on('/schedule', { api: jobs }, async (page) => {
    const dialog = await openJobForm(page);
    await dialog.getByRole('combobox', { name: 'Project' }).click();
    await page.getByRole('option', { name: 'demo' }).waitFor();
    await page.keyboard.press('Escape');
    await page.getByRole('option', { name: 'demo' }).waitFor({ state: 'hidden' });
    assert.equal(await dialog.isVisible(), true);
    await dialog.getByRole('combobox', { name: 'Project' }).click();
    await page.mouse.click(5, 5);
    assert.equal(await dialog.isVisible(), true, 'a click outside the dropdown closed the dialog too');
    await page.keyboard.press('Escape');
    await dialog.waitFor({ state: 'detached' });
  });
});

test('a click outside closes it, unless the press started inside or something was typed', async () => {
  await on('/schedule', { api: jobs }, async (page) => {
    let dialog = await openJobForm(page);
    await dialog.getByRole('heading').hover();
    await page.mouse.down();
    await page.mouse.move(5, 5);
    await page.mouse.up();
    assert.equal(await dialog.isVisible(), true);
    await page.mouse.click(5, 5);
    await dialog.waitFor({ state: 'detached' });

    dialog = await openJobForm(page);
    await dialog.getByRole('textbox', { name: 'Name' }).fill('Evening');
    await page.mouse.click(5, 5);
    await page.waitForTimeout(100);
    assert.equal(await dialog.getByRole('textbox', { name: 'Name' }).inputValue(), 'Evening');
  });
});

test('Enter saves, and nothing closes the dialog while it is saving', async () => {
  let release;
  const saved = new Promise((resolve) => { release = resolve; });
  await on('/schedule', { api: jobs }, async (page) => {
    await page.route('**/api/v1/cron', async (route) => {
      if (route.request().method() !== 'POST') return route.fallback();
      await saved;
      return route.fulfill({ json: { ok: true, data: {} } });
    });
    const dialog = await openJobForm(page);
    await dialog.getByRole('textbox', { name: 'Prompt' }).fill('Hi');
    await dialog.getByRole('combobox', { name: 'Chat' }).getByText('Mia on LINE').waitFor();
    await dialog.getByRole('textbox', { name: 'Name' }).fill('Evening');
    await page.keyboard.press('Enter');
    await dialog.locator('[aria-busy="true"]').waitFor();
    for (let i = 0; i < 3; i++) await page.keyboard.press('Escape');
    await page.waitForTimeout(100);
    assert.equal(await dialog.isVisible(), true);
    release();
    await dialog.waitFor({ state: 'detached' });
  });
});

test('deleting asks first with the focus on Cancel, and says there when it fails', async () => {
  const calls = [];
  let answer = refusal(500, 'disk full');
  const api = { ...jobs, '/cron/j1': (method) => { calls.push(method); return answer; } };
  await on('/schedule', { api }, async (page) => {
    const dialog = page.getByRole('alertdialog', { name: 'Delete this job?' });
    const ask = async () => {
      await page.getByRole('button', { name: 'More actions: Morning' }).click();
      await page.getByRole('menuitem', { name: 'Delete' }).click();
      await dialog.getByText('“Morning” will no longer run.').waitFor();
    };
    await ask();
    await page.keyboard.press('Enter');
    await dialog.waitFor({ state: 'detached' });
    assert.deepEqual(calls, []);

    await ask();
    await dialog.getByRole('button', { name: 'Delete' }).click();
    await dialog.getByRole('alert').getByText("This couldn't be deleted").waitFor();
    answer = {};
    await dialog.getByRole('button', { name: 'Delete' }).click();
    await dialog.waitFor({ state: 'detached' });
    assert.deepEqual(calls, ['DELETE', 'DELETE']);
  });
});

test('removing a provider of a project asks first', async () => {
  const calls = [];
  const api = {
    '/projects/demo': { name: 'demo', settings: {} },
    '/projects/demo/providers': { providers: [{ name: 'own' }] },
    '/projects/demo/providers/own': (method) => { calls.push(method); return {}; },
  };
  await on('/projects/demo', { api }, async (page) => {
    await page.locator('main').getByRole('tab', { name: 'Providers' }).click();
    await page.getByRole('button', { name: 'More actions: own' }).click();
    await page.getByRole('menuitem', { name: 'Remove' }).click();
    const dialog = page.getByRole('alertdialog', { name: 'Remove this provider?' });
    await dialog.waitFor();
    assert.deepEqual(calls, []);
    await dialog.getByRole('button', { name: 'Remove' }).click();
    await dialog.waitFor({ state: 'detached' });
    assert.deepEqual(calls, ['DELETE']);
  });
});

test('deleting a project offers a restart, then leaves the page', async () => {
  const restarts = [];
  const api = {
    '/projects/demo': (method) => (method === 'DELETE' ? { restart_required: true } : { name: 'demo', settings: {} }),
    '/restart': (method) => { restarts.push(method); return {}; },
  };
  await on('/projects/demo', { api }, async (page) => {
    await page.locator('main').getByRole('tab', { name: 'Settings' }).click();
    await page.getByRole('button', { name: 'Delete' }).click();
    await page.getByRole('alertdialog', { name: 'Delete Project' }).getByRole('button', { name: 'Delete' }).click();
    const restart = page.getByRole('alertdialog', { name: 'Restart required' });
    await restart.waitFor();
    assert.equal(await page.getByRole('alertdialog').count(), 1);
    assert.equal(await isInside(restart), true);
    await restart.getByRole('button', { name: 'Later' }).click();
    await page.waitForURL('**/projects');
    assert.deepEqual(restarts, []);
  });
});

test('a restart is confirmed, can fail and reports when the service is back', async () => {
  let answer = refusal(500, 'no');
  await on('/settings', { api: { '/restart': () => answer } }, async (page) => {
    await page.getByRole('button', { name: 'Restart', exact: true }).click();
    const dialog = page.getByRole('alertdialog', { name: 'Restart' });
    await dialog.getByText('Active sessions may be interrupted').waitFor();
    await dialog.getByRole('button', { name: 'Restart now' }).click();
    await dialog.getByRole('alert').getByText("cc-connect couldn't be restarted").waitFor();
    answer = {};
    await dialog.getByRole('button', { name: 'Retry' }).click();
    await dialog.getByText('Restarting service...').waitFor();
    await page.getByText('cc-connect is running again').waitFor();
    assert.equal(await dialog.count(), 0);
  });
});
