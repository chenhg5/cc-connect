import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const chat = (key, more) => ({ id: key, session_key: key, platform: key.split(':')[0], updated_at: '2020-03-07T12:00:00Z', ...more });
const job = { id: 'j1', project: 'demo', session_key: 'slack:C1:U1', cron_expr: '0 9 * * 1-5', prompt: 'Sum up', exec: '', description: 'Morning', enabled: true };

/** Opens the form for `editing`, or for a new job, and records what is sent. */
async function openForm({ editing, api, ...options } = {}) {
  const sent = [];
  const record = (method, body) => { if (method !== 'GET') sent.push(JSON.parse(body)); };
  const page = await app.open('/schedule', {
    ...options,
    api: {
      '/projects': { projects: [{ name: 'demo' }, { name: 'empty' }] },
      '/projects/demo/sessions': { sessions: [
        chat('slack:C1:U1', { chat_name: '#dev' }),
        chat('slack:C1:U1', { id: 'older', chat_name: '#old-name', updated_at: '2019-01-01T00:00:00Z' }),
        chat('line:U2', { user_name: 'Mia' }),
      ] },
      '/projects/empty/sessions': { sessions: [] },
      '/cron': { jobs: editing ? [editing] : [] },
      ...api,
    },
    prepare: (p) => p.on('request', (r) => { if (r.url().includes('/api/v1/cron')) record(r.method(), r.postData()); }),
  });
  await page.getByRole('button', { name: editing ? editing.description : 'Add job', exact: true }).first().click();
  const form = page.getByRole('dialog');
  await form.waitFor();
  return { page, form, sent };
}

const pick = async (page, form, field, option) => {
  await form.getByRole('combobox', { name: field, exact: true }).click();
  await page.getByRole('option', { name: option, exact: true }).click();
};

for (const [device, options] of Object.entries({ desktop: {}, phone })) {
  test(`a new job on a ${device} is sent with everything that was chosen`, async () => {
    const { page, form, sent } = await openForm(options);
    await form.getByText('Daily at 09:00, in the server\'s time zone.').waitFor();
    await form.getByRole('textbox', { name: 'Name' }).fill('Links');
    await form.getByRole('textbox', { name: 'Prompt' }).fill('Check the links');
    await pick(page, form, 'Schedule', 'Every week');
    await form.getByRole('button', { name: 'Wed' }).click();
    await form.getByRole('textbox', { name: 'Time' }).fill('17:45');
    await form.getByText('Every Monday and Wednesday at 17:45').waitFor();
    await pick(page, form, 'Project', 'demo');
    await pick(page, form, 'Chat', '#dev on Slack');
    await form.getByRole('button', { name: 'Add job' }).click();
    await form.waitFor({ state: 'detached' });
    assert.deepEqual(sent, [{
      description: 'Links', prompt: 'Check the links', exec: '', cron_expr: '45 17 * * 1,3',
      project: 'demo', session_key: 'slack:C1:U1', mode: '', silent: false,
    }]);
    await page.context().close();
  });
}

test('what is missing is said at the field, and nothing is sent', async () => {
  const { page, form, sent } = await openForm();
  const add = form.getByRole('button', { name: 'Add job' });
  await add.click();
  await form.getByText('Write what the agent should do.').waitFor();
  await form.getByText('Select a project.').waitFor();
  const prompt = form.getByRole('textbox', { name: 'Prompt' });
  await page.waitForFunction(() => document.activeElement?.tagName === 'TEXTAREA');
  assert.equal(await prompt.getAttribute('aria-invalid'), 'true');

  await prompt.fill('Hi');
  assert.equal(await form.getByText('Write what the agent should do.').count(), 0);
  await pick(page, form, 'Project', 'demo');
  await pick(page, form, 'Schedule', 'Cron expression');
  await form.getByRole('textbox', { name: 'Cron expression' }).fill(' ');
  await add.click();
  await form.getByText('Enter a cron expression.').waitFor();
  await form.getByText('Select a chat.').waitFor();
  assert.deepEqual(sent, []);
  await page.context().close();
});

test('a project without chats says how to get one', async () => {
  const { page, form } = await openForm();
  await pick(page, form, 'Project', 'empty');
  await form.getByText("Send this project's bot a message first.").waitFor();
  assert.equal(await form.getByRole('combobox', { name: 'Chat' }).isDisabled(), true);
  await page.context().close();
});

test('chats that cannot be read are reported', async () => {
  const { page, form } = await openForm({ api: { '/projects/demo/sessions': refusal(500, 'broken') } });
  await pick(page, form, 'Project', 'demo');
  await form.getByText("The chats of demo couldn't be loaded").waitFor();
  await page.context().close();
});

test('editing sends only what changed', async () => {
  // Written differently from how the form would write it.
  const { page, form, sent } = await openForm({ editing: { ...job, cron_expr: '00 09 * * MON-FRI' }, api: { '/cron/j1': {} } });
  assert.equal(await form.getByRole('combobox', { name: 'Schedule' }).innerText(), 'Weekdays');
  assert.equal(await form.getByRole('textbox', { name: 'Time' }).inputValue(), '09:00');
  await form.getByRole('combobox', { name: 'Chat' }).getByText('#dev on Slack').waitFor();
  await form.getByRole('textbox', { name: 'Name' }).fill('Evening');
  await form.getByRole('button', { name: 'Save' }).click();
  await form.waitFor({ state: 'detached' });
  assert.deepEqual(sent, [{ description: 'Evening' }]);
  await page.context().close();
});

test('a job can become a command, and the prompt is removed', async () => {
  const { page, form, sent } = await openForm({ editing: job, api: { '/cron/j1': {} } });
  await form.getByRole('radio', { name: 'Ask the agent' }).press('ArrowRight');
  assert.equal(await form.getByRole('radio', { name: 'Run a command' }).getAttribute('aria-checked'), 'true');
  await form.getByRole('textbox', { name: 'Command' }).fill('npm test');
  await form.getByRole('button', { name: 'Save' }).click();
  await form.waitFor({ state: 'detached' });
  assert.deepEqual(sent, [{ prompt: '', exec: 'npm test' }]);
  await page.context().close();
});

test('an expression that the form cannot show in fields is kept as it is', async () => {
  const { page, form, sent } = await openForm({ editing: { ...job, cron_expr: '*/7 * * * *' }, api: { '/cron/j1': {} } });
  assert.equal(await form.getByRole('textbox', { name: 'Cron expression' }).inputValue(), '*/7 * * * *');
  await form.getByText('Minute, hour, day, month and weekday').waitFor();
  await form.getByRole('button', { name: 'Save' }).click();
  await form.waitFor({ state: 'detached' });
  assert.deepEqual(sent, []);
  await page.context().close();
});

test('one weekday always stays selected', async () => {
  const { page, form } = await openForm({ editing: { ...job, cron_expr: '0 9 * * 1' } });
  const monday = form.getByRole('button', { name: 'Mon' });
  await monday.press('Enter');
  assert.equal(await monday.getAttribute('aria-pressed'), 'true');
  await page.context().close();
});

test('a job without a name is listed by what it runs', async () => {
  const page = await app.open('/schedule', { api: { '/projects': { projects: [] }, '/cron': { jobs: [{ ...job, description: '' }] } } });
  await page.locator('main').getByRole('button', { name: 'Sum up', exact: true }).waitFor();
  assert.equal(await page.locator('main').getByText('Sum up', { exact: true }).count(), 1);
  await page.context().close();
});

const time = (form) => form.getByRole('textbox', { name: 'Time' });

test('a time can be typed in short, and text that is no time is undone', async () => {
  const { page, form } = await openForm();
  await time(form).fill('730');
  await time(form).press('Tab');
  assert.equal(await time(form).inputValue(), '07:30');
  await time(form).fill('soon');
  await time(form).press('Tab');
  assert.equal(await time(form).inputValue(), '07:30');
  await form.getByText('Daily at 07:30').waitFor();
  await page.context().close();
});

test('the time picker works with the keyboard', async () => {
  const { page, form } = await openForm({ editing: { ...job, cron_expr: '3 9 * * *' } });
  await time(form).press('ArrowDown');
  const picker = page.getByRole('dialog', { name: 'Pick a time' });
  await picker.waitFor();
  await page.waitForFunction(() => document.activeElement?.role === 'listbox');
  await page.keyboard.press('ArrowDown');
  await page.keyboard.press('ArrowRight');
  // The minute that isn't a multiple of five is in the list too.
  assert.equal(await picker.getByRole('listbox', { name: 'Minute' }).getByRole('option', { selected: true }).innerText(), '03');
  await page.keyboard.press('ArrowDown');
  assert.equal(await time(form).inputValue(), '10:05');
  await page.keyboard.press('Enter');
  await picker.waitFor({ state: 'hidden' });
  assert.equal(await time(form).evaluate((n) => n === document.activeElement), true);
  await page.context().close();
});

for (const [device, options] of Object.entries({ desktop: {}, 'low window': { viewport: { width: 1000, height: 420 } }, phone })) {
  test(`the time picker fits on the screen and closes after the minute: ${device}`, async () => {
    const { page, form } = await openForm(options);
    await form.getByRole('button', { name: 'Pick a time' }).click();
    const picker = page.getByRole('dialog', { name: 'Pick a time' });
    await picker.waitFor();
    const box = await picker.boundingBox();
    const { width, height } = page.viewportSize();
    assert.ok(box.x >= 0 && box.y >= 0 && box.x + box.width <= width && box.y + box.height <= height, JSON.stringify(box));
    await picker.getByRole('listbox', { name: 'Hour' }).getByRole('option', { name: '22' }).click();
    assert.equal(await picker.isVisible(), true);
    await picker.getByRole('listbox', { name: 'Minute' }).getByRole('option', { name: '55' }).click();
    await picker.waitFor({ state: 'hidden' });
    assert.equal(await time(form).inputValue(), '22:55');
    assert.equal(await form.isVisible(), true);
    await page.context().close();
  });
}

test('opened options scroll into view above the buttons', async () => {
  const { page, form } = await openForm({ viewport: { width: 1000, height: 500 } });
  await form.getByText('More options').click();
  const footer = await form.locator('.modal-footer').boundingBox();
  await page.waitForFunction((y) => document.querySelector('dialog details [role=switch]').getBoundingClientRect().bottom <= y, footer.y);
  await page.context().close();
});
