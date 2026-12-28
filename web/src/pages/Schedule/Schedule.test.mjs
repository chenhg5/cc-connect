import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const job = { id: 'j1', project: 'demo', cron_expr: '0 9 * * *', prompt: 'Hi', description: 'Morning', enabled: true };
const reason = 'open /data/crons.json: no space left on device';

async function open(api) {
  let nativeDialogs = 0;
  const page = await app.open('/schedule', {
    api: { '/projects': { projects: [{ name: 'demo' }] }, '/cron': { jobs: [job] }, ...api },
    prepare: (p) => p.on('dialog', (d) => { nativeDialogs++; return d.dismiss(); }),
  });
  return { page, dialogs: () => nativeDialogs };
}

test('a failed action says so in plain words and keeps the reason behind Details', async () => {
  const { page, dialogs } = await open({ '/cron/j1': refusal(500, reason) });
  await page.getByRole('switch', { name: 'Run Morning on schedule' }).click();
  const alert = page.getByRole('alert');
  await alert.getByText("This didn't work").waitFor();
  assert.equal(await alert.getByText(reason).isVisible(), false);
  await alert.getByText('Details').click();
  assert.equal(await alert.getByText(reason).isVisible(), true);
  await page.getByRole('button', { name: 'Close' }).click();
  await alert.waitFor({ state: 'detached' });
  assert.equal(dialogs(), 0);
  await page.context().close();
});

test('a refused job keeps the form open with what was typed', async () => {
  const sessions = { sessions: [{ id: 's1', session_key: 'line:1', platform: 'line', user_name: 'Mia' }] };
  const { page, dialogs } = await open({ '/projects/demo/sessions': sessions, '/cron': (method) => (method === 'POST' ? refusal(400, 'invalid cron expression') : { jobs: [job] }) });
  await page.getByRole('button', { name: 'Add job' }).click();
  const description = page.getByRole('textbox', { name: 'Name' });
  await page.getByRole('textbox', { name: 'Prompt' }).fill('Hi');
  await page.getByRole('combobox', { name: 'Chat' }).getByText('Mia on LINE').waitFor();
  await description.fill('Evening');
  await page.getByRole('button', { name: 'Add job' }).last().click();
  await page.getByRole('alert').getByText("This couldn't be saved").waitFor();
  assert.equal(await description.inputValue(), 'Evening');
  assert.equal(dialogs(), 0);
  await page.context().close();
});

test('an old failure of a job is shown on its row without opening the job', async () => {
  const { page } = await open({ '/cron': { jobs: [{ ...job, last_error: 'exit status 1' }] } });
  await page.locator('main').getByText('Failed').locator('visible=true').waitFor();
  await page.getByText('Details').click();
  assert.equal(await page.getByText('exit status 1').isVisible(), true);
  assert.equal(await page.getByRole('textbox', { name: 'Name' }).count(), 0);
  assert.equal(await page.getByRole('alert').count(), 0);
  await page.context().close();
});

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const visible = (page, text) => page.locator('main').getByText(text).locator('visible=true');

for (const [device, options] of Object.entries({ desktop: {}, tablet: { viewport: { width: 800, height: 900 } }, phone })) {
  test(`a row shows the job, its schedule and its last run on a ${device}`, async () => {
    const jobs = [
      { ...job, last_run: '2020-03-07T12:00:00Z' },
      { ...job, id: 'j2', description: '', prompt: '', exec: 'make check', cron_expr: '1 2 3 4 5', last_run: '0001-01-01T00:00:00Z' },
    ];
    const page = await app.open('/schedule', { ...options, api: { '/cron': { jobs } } });
    await visible(page, 'Daily at 09:00').waitFor();
    const rows = page.locator('main').getByRole('listitem');
    for (const [i, texts] of [['Morning', 'demo', 'Succeeded', 'Mar 7, 2020'], ['make check', '1 2 3 4 5', 'Not run yet']].entries()) {
      for (const text of texts) assert.equal(await rows.nth(i).getByText(text, { exact: true }).locator('visible=true').count(), 1, text);
    }
    assert.equal(await page.locator('main').evaluate((n) => [...n.querySelectorAll('*')].every((e) => e.scrollLeft === 0) && document.documentElement.scrollWidth <= innerWidth), true);

    // Anywhere on the row opens the job.
    const box = await rows.first().boundingBox();
    await page.mouse.click(box.x + box.width / 2, box.y + 8);
    assert.equal(await page.getByRole('dialog').getByRole('textbox', { name: 'Name' }).inputValue(), 'Morning');
    await page.context().close();
  });
}

test('the switch turns a job off and doesn\'t open it', async () => {
  let enabled = true;
  const page = await app.open('/schedule', { api: {
    '/cron': () => ({ jobs: [{ ...job, enabled }] }),
    '/cron/j1': (method) => { assert.equal(method, 'PATCH'); enabled = false; return {}; },
  } });
  const toggle = page.getByRole('switch', { name: 'Run Morning on schedule' });
  assert.equal(await toggle.getAttribute('aria-checked'), 'true');
  await toggle.click();
  await page.waitForFunction(() => document.querySelector('[role=switch]').getAttribute('aria-checked') === 'false');
  assert.equal(await page.getByRole('dialog').count(), 0);
  await page.context().close();
});

test('a job that was started shows as running until its result is there', async () => {
  let current = { ...job, last_run: '2020-03-07T12:00:00Z' };
  const page = await app.open('/schedule', { api: { '/cron': () => ({ jobs: [current] }), '/cron/j1/exec': {} } });
  const run = page.getByRole('button', { name: 'Run now: Morning' });
  await run.click();
  await visible(page, 'Running').waitFor();
  assert.equal(await run.isDisabled(), true);
  current = { ...current, last_run: '2020-03-08T12:00:00Z', last_error: 'exit status 2' };
  await visible(page, 'Failed').first().waitFor();
  assert.equal(await page.getByRole('status').getByText('Morning: Failed').count(), 1);
  assert.equal(await run.isEnabled(), true);
  await page.getByRole('navigation').getByText('1 failed').waitFor();
  await page.context().close();
});

test('a job that could not be started is not shown as running', async () => {
  const { page } = await open({ '/cron/j1/exec': refusal(400, 'project "demo" not found') });
  await page.getByRole('button', { name: 'Run now: Morning' }).click();
  await page.getByRole('alert').getByText("This didn't work").waitFor();
  assert.equal(await page.locator('main').getByText('Running').count(), 0);
  await page.context().close();
});

// Opens the page with a clock that the test moves, and counts the reads of the jobs and the starts.
async function openWithClock(answer, options = {}) {
  const calls = { reads: 0, runs: 0 };
  const page = await app.open('/schedule', {
    ...options,
    api: {
      '/cron': () => { calls.reads++; return answer(calls); },
      '/cron/j1/exec': () => { calls.runs++; return {}; },
    },
    prepare: (p) => p.clock.install(),
  });
  const pass = async (seconds) => {
    for (let i = 0; i < seconds; i++) {
      await page.clock.runFor(1000);
      // Lets the answers in.
      if (i % 3 === 0) await page.evaluate(() => fetch('/').then((r) => r.text()));
    }
  };
  return { page, calls, pass };
}
const unknownResult = "Couldn't confirm the result. Refresh to check.";
const runNow = (page) => page.getByRole('button', { name: 'Run now: Morning' });

test('the watching ends when the result can\'t be read, and says so', async () => {
  const { page, calls, pass } = await openWithClock(({ runs }) => (runs ? refusal(500, 'broken') : { jobs: [job] }));
  await runNow(page).click();
  await visible(page, 'Running').waitFor();
  await pass(20);
  await visible(page, unknownResult).first().waitFor();
  assert.equal(await page.getByRole('status').getByText(unknownResult).count(), 1);
  const { reads } = calls;
  await pass(60);
  // The navigation reads the jobs once a minute.
  assert.ok(calls.reads <= reads + 1, `${calls.reads} reads after ${reads}`);
  await page.context().close();
});

test('the watching ends when there is no result for a long time, and Refresh shows a later one', async () => {
  let current = { ...job, last_run: '2020-03-07T12:00:00Z' };
  const { page, calls, pass } = await openWithClock(() => ({ jobs: [current] }));
  await runNow(page).click();
  await pass(500);
  assert.equal(await visible(page, 'Running').count(), 1);
  await pass(150);
  await visible(page, unknownResult).first().waitFor();
  const { reads } = calls;
  await pass(60);
  // The navigation reads the jobs once a minute.
  assert.ok(calls.reads <= reads + 1, `${calls.reads} reads after ${reads}`);
  assert.ok(reads < 90, `${reads} reads`);

  current = { ...current, last_run: '2020-03-08T12:00:00Z' };
  await page.getByRole('button', { name: 'Refresh' }).click();
  await visible(page, 'Succeeded').waitFor();
  assert.equal(await visible(page, unknownResult).count(), 0);
  await page.context().close();
});

// The two ways in which the watching ends without a result, and what makes them happen.
for (const [why, seconds, answer] of [
  ['failed checks', 20, ({ runs }) => (runs ? refusal(500, 'broken') : { jobs: [job] })],
  ['a long time', 650, () => ({ jobs: [job] })],
]) {
  test(`after ${why} without a result, another run has to be confirmed`, async () => {
    for (const options of [{}, phone]) {
      const { page, calls, pass } = await openWithClock(answer, options);
      const start = async () => {
        if (options !== phone) return runNow(page).click();
        await page.getByRole('button', { name: 'More actions: Morning' }).tap();
        await page.getByRole('menuitem', { name: 'Run now' }).tap();
      };
      const question = page.getByRole('alertdialog', { name: 'Run this job again?' });
      await start();
      await pass(seconds);
      await visible(page, unknownResult).first().waitFor();

      await start();
      await question.waitFor();
      await question.getByRole('button', { name: 'Cancel' }).click();
      await question.waitFor({ state: 'detached' });
      assert.equal(calls.runs, 1);
      assert.equal(await visible(page, unknownResult).count() > 0, true);

      await start();
      await question.getByRole('button', { name: 'Run anyway' }).evaluate((n) => { n.click(); n.click(); });
      await visible(page, 'Running').waitFor();
      await question.waitFor({ state: 'detached' });
      assert.equal(calls.runs, 2);
      await page.context().close();
    }
  });
}

test('a second run that is refused doesn\'t hide that the first may still be going', async () => {
  const { page, pass } = await openWithClock(() => ({ jobs: [job] }));
  await runNow(page).click();
  await pass(650);
  await visible(page, unknownResult).first().waitFor();
  await page.route('**/cron/j1/exec', (route) => route.fulfill({ status: 500, json: { ok: false, error: 'busy' } }));
  await runNow(page).click();
  await page.getByRole('button', { name: 'Run anyway' }).click();
  await page.getByRole('alert').getByText("This didn't work").waitFor();
  assert.ok(await visible(page, unknownResult).count() > 0);
  await page.context().close();
});

test('a run is still known after a visit to another page', async () => {
  const { page, calls, pass } = await openWithClock(() => ({ jobs: [job] }));
  await runNow(page).click();
  const running = page.locator('main').getByRole('listitem')
    .filter({ has: runNow(page) }).getByText('Running', { exact: true }).locator('visible=true');
  await running.waitFor();
  const places = page.getByRole('navigation');
  await places.getByRole('link', { name: 'Home' }).click();
  await page.getByRole('heading', { name: 'Home', exact: true }).waitFor();
  await places.getByRole('link', { name: 'Schedule' }).click();
  await running.waitFor();
  assert.equal(await runNow(page).isDisabled(), true);
  const { reads } = calls;
  await pass(7);
  assert.ok(calls.reads > reads);
  await page.context().close();
});

test('a slow answer is waited for before the next check', async () => {
  const { page, calls, pass } = await openWithClock(() => ({ jobs: [job] }));
  // The navigation reads the jobs after the start. That is not one of the checks.
  const before = calls.reads;
  await runNow(page).click();
  while (calls.reads === before) await page.waitForTimeout(20);
  let now = 0;
  let most = 0;
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route('**/api/v1/cron*', async (route) => {
    most = Math.max(most, ++now);
    await held;
    now--;
    await route.fallback();
  });
  await pass(12);
  assert.deepEqual([now, most], [1, 1]);
  const { reads } = calls;
  release();
  await pass(4);
  assert.ok(calls.reads > reads);
  await page.context().close();
});

test('nothing is checked while the page is hidden, and that time doesn\'t count', async () => {
  const { page, calls, pass } = await openWithClock(() => ({ jobs: [job] }));
  const setHidden = (hidden) => page.evaluate((value) => {
    Object.defineProperty(document, 'hidden', { configurable: true, value });
    document.dispatchEvent(new Event('visibilitychange'));
  }, hidden);
  await runNow(page).click();
  await pass(4);
  await setHidden(true);
  await pass(4);
  const { reads } = calls;
  await page.clock.fastForward('20:00');
  await pass(4);
  assert.equal(calls.reads, reads);
  await setHidden(false);
  await pass(5);
  assert.ok(calls.reads > reads);
  assert.equal(await visible(page, 'Running').count(), 1);
  await page.context().close();
});

test('a running job can\'t be started again, from the button or the menu', async () => {
  for (const options of [{}, phone]) {
    const { page, calls } = await openWithClock(() => ({ jobs: [job] }), options);
    if (options === phone) {
      await page.getByRole('button', { name: 'More actions: Morning' }).tap();
      const item = page.getByRole('menuitem', { name: 'Run now' });
      // Twice before anything is drawn again.
      await item.evaluate((n) => { n.click(); n.click(); });
      await visible(page, 'Running').waitFor();
      await page.getByRole('button', { name: 'More actions: Morning' }).tap();
      assert.equal(await item.getAttribute('aria-disabled'), 'true');
      await item.tap({ force: true });
      assert.equal(await page.getByRole('menu').isVisible(), true);
    } else {
      await runNow(page).evaluate((n) => { n.click(); n.click(); });
      await visible(page, 'Running').waitFor();
      assert.equal(await runNow(page).isDisabled(), true);
    }
    await page.waitForTimeout(200);
    assert.equal(calls.runs, 1);
    await page.context().close();
  }
});

test('the link from home scrolls to the job', async () => {
  const jobs = Array.from({ length: 40 }, (_, i) => ({ ...job, id: `j/${i}`, description: `Job ${i}.` }));
  jobs[35].last_error = 'exit 1';
  const page = await app.open('/', { api: { '/cron': { jobs }, '/projects': { projects: [] } } });
  await page.getByRole('link', { name: 'Open schedule' }).click();
  await page.getByText('Job 35.').waitFor();
  await page.waitForFunction(() => {
    const row = document.getElementById('job-j/35')?.getBoundingClientRect();
    return row && row.top > 52 && row.bottom < innerHeight;
  });
  await page.context().close();
});

test('without jobs the page says what a job is', async () => {
  const { page } = await open({ '/cron': { jobs: [] } });
  await page.getByText('A job sends a prompt to an agent').waitFor();
  await page.context().close();
});
