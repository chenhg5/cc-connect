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
  await page.getByText('Morning').hover();
  await page.getByTitle('Turn off').click();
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

test('an old failure of a job is shown on its card without opening the job', async () => {
  const { page } = await open({ '/cron': { jobs: [{ ...job, last_error: 'exit status 1' }] } });
  await page.getByText('The last run failed').waitFor();
  await page.getByText('Details').click();
  assert.equal(await page.getByText('exit status 1').isVisible(), true);
  assert.equal(await page.getByRole('textbox', { name: 'Description' }).count(), 0);
  assert.equal(await page.getByRole('alert').count(), 0);
  await page.context().close();
});
