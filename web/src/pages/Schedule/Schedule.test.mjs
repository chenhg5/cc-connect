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
  const { page, dialogs } = await open({ '/cron': (method) => (method === 'POST' ? refusal(400, 'invalid cron expression') : { jobs: [job] }) });
  await page.getByRole('button', { name: 'Add job' }).click();
  const description = page.getByRole('textbox', { name: 'Description' });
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
  assert.equal(await page.getByRole('textbox', { name: 'Description' }).count(), 0);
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
    for (const [i, texts] of [['Hi', 'demo', 'Succeeded', 'Mar 7, 2020'], ['j2', 'make check', '1 2 3 4 5', 'Not run yet']].entries()) {
      for (const text of texts) assert.equal(await rows.nth(i).getByText(text, { exact: true }).locator('visible=true').count(), 1, text);
    }
    assert.equal(await page.locator('main').evaluate((n) => [...n.querySelectorAll('*')].every((e) => e.scrollLeft === 0) && document.documentElement.scrollWidth <= innerWidth), true);

    // Anywhere on the row opens the job.
    const box = await rows.first().boundingBox();
    await page.mouse.click(box.x + box.width / 2, box.y + 8);
    assert.equal(await page.getByRole('dialog').getByRole('textbox', { name: 'Description' }).inputValue(), 'Morning');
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
  assert.equal(await page.getByText('Running').count(), 0);
  await page.context().close();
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
