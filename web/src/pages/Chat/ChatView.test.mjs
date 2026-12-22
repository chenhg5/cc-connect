import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true };
const slack = {
  id: 's1', session_key: 'slack:C1:U1', name: 'Fix checkout', platform: 'slack', agent_type: 'claudecode', active: true,
  live: true, created_at: '2026-12-01T10:00:00Z', updated_at: '2026-12-01T10:00:00Z', history_count: 2, chat_name: '#dev', user_name: 'Mia',
};
const web = { ...slack, id: 'w1', session_key: 'bridge:web-admin:demo', name: 'Web', platform: 'bridge', updated_at: '2026-11-01T10:00:00Z', chat_name: '', user_name: '' };
const said = (role, content) => ({ role, content, timestamp: '2026-12-01T10:00:00Z' });
const status = { bridge: { enabled: true, listening: true, port: 1, path: '/bridge/ws' } };
const api = {
  '/status': status,
  '/projects/demo/sessions': { sessions: [slack, web], active_keys: {} },
  '/projects/demo/sessions/s1': { ...slack, history: [said('user', 'Why does it hang?'), said('assistant', 'The lock is held.')] },
  '/projects/demo/sessions/w1': { ...web, history: [said('user', 'From the web')] },
};

/** Opens a chat with a bridge. `sent` has the messages and actions of the page, and `emit` answers in the picked chat. */
async function openChat(route = '/chats/demo/s1', { answer = {}, ...options } = {}) {
  const sent = [];
  const bridge = { online: true, sockets: 0 };
  const page = await app.open(route, {
    api,
    waitUntil: 'load',
    ...options,
    prepare: async (p) => {
      await options.prepare?.(p);
      await p.routeWebSocket(/\/bridge\//, (ws) => {
        if (!bridge.online) { ws.close(); return; }
        bridge.sockets++;
        bridge.ws = ws;
        ws.onMessage((raw) => {
          const message = JSON.parse(raw);
          if (message.type === 'register') ws.send(JSON.stringify({ type: 'register_ack', ok: true }));
          if (!['message', 'card_action', 'preview_ack'].includes(message.type)) return;
          sent.push(message);
          const reply = answer[message.content ?? message.action];
          if (reply) emit(reply);
        });
      });
    },
  });
  const emit = (frame) => bridge.ws.send(JSON.stringify({ session_key: slack.session_key, session_id: 's1', reply_ctx: '', ...frame }));
  const field = page.getByRole('textbox', { name: 'Message' });
  await field.waitFor();
  await page.getByRole('button', { name: 'Commands' }).and(page.locator(':enabled')).waitFor();
  return { page, field, sent, emit, bridge, log: page.getByRole('log') };
}
const contents = (sent) => sent.map((m) => m.content ?? m.action);

test('a chat shows its history, and messages go to that chat', async () => {
  const { page, field, sent, emit, log } = await openChat();
  assert.equal(await page.getByRole('heading', { level: 1 }).innerText(), 'Fix checkout');
  await page.getByText('demo, Slack, #dev · Mia').waitFor();
  await log.getByText('The lock is held.').waitFor();

  await field.fill('Thanks');
  await field.press('Enter');
  await log.getByText('Thanks').waitFor();
  assert.equal(await field.inputValue(), '');
  assert.equal(sent[0].session_key, slack.session_key);
  assert.equal(sent[0].session_id, 's1');

  emit({ type: 'typing_start' });
  await page.getByRole('status', { name: 'Claude Code is working' }).waitFor();
  emit({ type: 'preview_start', ref_id: 'r1', content: 'You are' });
  await log.getByText('You are').waitFor();
  const { preview_handle } = sent.find((m) => m.type === 'preview_ack');
  emit({ type: 'update_message', preview_handle, content: 'You are welcome' });
  await log.getByText('You are welcome').waitFor();
  emit({ type: 'typing_stop' });
  await page.locator('.caret').waitFor({ state: 'detached' });

  // Another chat of the same project stays out.
  emit({ type: 'reply', session_id: 's9', content: 'For somebody else' });
  emit({ type: 'reply', content: 'Last' });
  await log.getByText('Last').waitFor();
  assert.equal(await log.getByText('For somebody else').count(), 0);
  await page.context().close();
});

test('without a chat in the address the web chat opens, not the latest chat of the project', async () => {
  const { page, field, sent, log } = await openChat('/chats/demo');
  assert.equal(await page.getByRole('heading', { level: 1 }).innerText(), 'Web chat');
  await log.getByText('From the web').waitFor();
  assert.equal(await log.getByText('The lock is held.').count(), 0);
  await field.fill('Hello');
  await field.press('Enter');
  await log.getByText('Hello').waitFor();
  assert.equal(sent[0].session_key, web.session_key);
  assert.equal(sent[0].session_id, undefined);
  await page.context().close();
});

test('New chat starts in the web chat, also from a chat of another app', async () => {
  const { page, sent, log } = await openChat();
  await page.getByRole('button', { name: 'New chat' }).first().click();
  await page.waitForURL('**/chats/demo');
  await log.getByText('/new').waitFor();
  assert.equal(await log.getByText('From the web').count(), 0);
  assert.deepEqual(sent.map((m) => [m.content, m.session_key, m.session_id]), [['/new', web.session_key, undefined]]);
  await page.context().close();
});

test('Shift+Enter starts a new line and the box grows with it; Enter that ends a word in an input method sends nothing', async () => {
  const { page, field, sent, log } = await openChat();
  await field.pressSequentially('One');
  const { height } = await field.boundingBox();
  await field.press('Shift+Enter');
  await field.pressSequentially('Two');
  assert.ok((await field.boundingBox()).height > height);
  await field.dispatchEvent('keydown', { key: 'Enter', isComposing: true });
  assert.deepEqual(sent, []);
  await field.press('Enter');
  await log.getByText('One\nTwo').waitFor();
  assert.deepEqual(contents(sent), ['One\nTwo']);
  assert.equal((await field.boundingBox()).height, height);
  await page.context().close();
});

test('a slash lists the commands, and the answer opens in a dialog', async () => {
  const card = (title) => ({ type: 'card', card: { header: { title }, elements: [{ type: 'actions', buttons: [{ text: 'Use opus', value: 'act:/model opus' }] }, { type: 'list_item', text: '**/mode**  Mode', btn_text: '▶', btn_value: 'cmd:/mode' }] } });
  const { page, field, sent, log } = await openChat('/chats/demo/s1', { answer: { '/model': card('Pick a model'), 'act:/model opus': card('Using opus') } });
  const list = page.getByRole('listbox', { name: 'Commands' });
  await field.pressSequentially('/mod');
  await list.waitFor();
  assert.deepEqual(await list.getByRole('option').evaluateAll((all) => all.map((o) => o.lastChild.textContent)), ['/model', '/mode', '/delete-mode']);
  await field.press('ArrowDown');
  assert.equal(await list.getByRole('option', { selected: true }).getAttribute('id'), await field.getAttribute('aria-activedescendant'));
  await field.press('ArrowUp');
  await field.press('Enter');
  const dialog = page.getByRole('dialog', { name: 'Pick a model' });
  await dialog.waitFor();
  assert.equal(await field.inputValue(), '');
  await dialog.getByRole('button', { name: '/mode' }).waitFor();
  await dialog.getByRole('button', { name: 'Use opus' }).click();
  await page.getByRole('dialog', { name: 'Using opus' }).waitFor();
  await page.keyboard.press('Escape');
  await page.getByRole('dialog').waitFor({ state: 'detached' });
  assert.deepEqual(contents(sent), ['/model', 'act:/model opus']);
  // None of it is part of the conversation.
  assert.equal(await log.getByText('model').count(), 0);
  await page.context().close();
});

test('a dialog stays with its chat: it is gone after Back and Forward, and a late answer opens nothing', async () => {
  const model = { type: 'card', card: { header: { title: 'Pick a model' }, elements: [{ type: 'actions', buttons: [{ text: 'Use opus', value: 'act:/model opus' }] }] } };
  const second = { ...slack, id: 's2', session_key: 'slack:C2:U1', name: 'Second chat' };
  const { page, field, sent, emit, log } = await openChat('/chats/demo/s2', {
    api: {
      ...api,
      '/projects/demo/sessions': { sessions: [slack, second, web], active_keys: {} },
      '/projects/demo/sessions/s2': { ...second, history: [said('user', 'In the second')] },
    },
  });
  const title = (name) => page.getByRole('heading', { level: 1, name, includeHidden: true }).waitFor();
  const picker = page.getByRole('dialog', { name: 'Chats of this project' });
  await page.getByRole('button', { name: 'Chats of this project' }).click();
  // Also when the open chat is chosen.
  await picker.getByRole('link', { name: /Second chat/ }).click();
  await picker.waitFor({ state: 'detached' });
  await page.getByRole('button', { name: 'Chats of this project' }).click();
  await picker.getByRole('link', { name: /Fix checkout/ }).click();
  await picker.waitFor({ state: 'detached' });
  await title('Fix checkout');
  await log.getByText('The lock is held.').waitFor();

  await field.fill('/model');
  await field.press('Enter');
  await page.getByRole('dialog', { name: 'Model' }).waitFor();
  emit(model);
  await page.getByRole('dialog', { name: 'Pick a model' }).waitFor();
  await page.goBack();
  await title('Second chat');
  await page.getByRole('dialog').waitFor({ state: 'detached' });
  await log.getByText('In the second').waitFor();
  await page.goForward();
  await title('Fix checkout');
  await log.getByText('The lock is held.').waitFor();
  assert.equal(await page.getByRole('dialog').count(), 0);

  // This time the answer comes when the other chat is open.
  await field.fill('/model');
  await field.press('Enter');
  await page.getByRole('dialog', { name: 'Model' }).waitFor();
  await page.goBack();
  await log.getByText('In the second').waitFor();
  emit(model);
  emit({ session_key: second.session_key, session_id: 's2', type: 'reply', content: 'For the second' });
  await log.getByText('For the second').waitFor();
  assert.equal(await page.getByRole('dialog').count(), 0);
  assert.equal(await page.getByText('Use opus').count(), 0);
  await field.fill('Hello');
  await field.press('Enter');
  await log.getByText('Hello').waitFor();
  assert.deepEqual(sent.map((m) => [m.content ?? m.action, m.session_key, m.session_id]), [
    ['/model', slack.session_key, 's1'], ['/model', slack.session_key, 's1'], ['Hello', second.session_key, 's2'],
  ]);

  // The list closes with Forward, too.
  await page.getByRole('button', { name: 'Chats of this project' }).click();
  await picker.waitFor();
  await page.goForward();
  await picker.waitFor({ state: 'detached' });
  await page.context().close();
});

test('Escape closes the commands and the text can be sent as it is', async () => {
  const { page, field, sent } = await openChat();
  await field.pressSequentially('/st');
  const list = page.getByRole('listbox', { name: 'Commands' });
  await list.waitFor();
  await field.press('Escape');
  await list.waitFor({ state: 'detached' });
  await field.press('Enter');
  await page.waitForTimeout(100);
  assert.deepEqual(contents(sent), ['/st']);
  await page.context().close();
});

test('a command chosen with the button leaves a written message alone', async () => {
  const { page, field, sent } = await openChat();
  await field.fill('Not finished');
  await page.getByRole('button', { name: 'Commands' }).click();
  await page.getByRole('option', { name: 'Stop the agent' }).click();
  await page.getByRole('listbox').waitFor({ state: 'detached' });
  assert.equal(await field.inputValue(), 'Not finished');
  assert.deepEqual(contents(sent), ['/stop']);
  await page.context().close();
});

test('an answer that comes after the dialog was closed goes into the chat', async () => {
  const { page, field, emit, log } = await openChat();
  await field.fill('/status');
  await field.press('Enter');
  await page.getByRole('dialog', { name: 'Status' }).waitFor();
  await page.keyboard.press('Escape');
  await page.getByRole('dialog').waitFor({ state: 'detached' });
  emit({ type: 'reply', content: 'All good' });
  await log.getByText('All good').waitFor();
  await page.context().close();
});

test('the agent can be stopped while it works, and its questions answered', async () => {
  const { page, field, sent, emit } = await openChat();
  emit({ type: 'typing_start' });
  await page.getByRole('button', { name: 'Stop', exact: true }).click();
  await field.fill('One more thing');
  await page.getByRole('button', { name: 'Send' }).waitFor();
  emit({ type: 'buttons', content: 'May I?', buttons: [[{ text: 'Allow', data: 'perm:allow' }, { text: 'Deny', data: 'perm:deny' }]] });
  await page.getByRole('button', { name: 'Deny' }).click();
  await page.waitForTimeout(100);
  assert.deepEqual(contents(sent), ['/stop', 'perm:deny']);
  await page.context().close();
});

test('new text is followed at the end, but not while someone reads further up', async () => {
  const long = Array.from({ length: 60 }, (_, i) => said(i % 2 ? 'assistant' : 'user', `Message number ${i}`));
  const { page, field, emit, log } = await openChat('/chats/demo/s1', { api: { ...api, '/projects/demo/sessions/s1': { ...slack, history: long } } });
  const fromEnd = () => log.evaluate((el) => Math.round(el.scrollHeight - el.scrollTop - el.clientHeight));
  const latest = page.getByRole('button', { name: 'Go to the latest message' });
  await log.getByText('Message number 59').waitFor();
  assert.ok(await fromEnd() <= 1);
  emit({ type: 'reply', content: 'A\n\nB\n\nC\n\nD' });
  await log.getByText('D', { exact: true }).waitFor();
  await page.waitForTimeout(100);
  assert.ok(await fromEnd() <= 1);

  await log.evaluate((el) => { el.scrollTop = 100; });
  await latest.waitFor();
  emit({ type: 'reply', content: 'While reading' });
  await log.getByText('While reading').waitFor({ state: 'attached' });
  await page.waitForTimeout(100);
  assert.equal(await log.evaluate((el) => el.scrollTop), 100);
  await latest.click();
  await latest.waitFor({ state: 'detached' });
  assert.ok(await fromEnd() <= 1);

  await log.evaluate((el) => { el.scrollTop = 100; });
  await latest.waitFor();
  await field.fill('My answer');
  await field.press('Enter');
  await latest.waitFor({ state: 'detached' });
  assert.ok(await fromEnd() <= 1);
  await page.context().close();
});

test('a lost connection keeps the text, and what was missed is loaded afterwards', async () => {
  const history = [said('user', 'Go')];
  const { page, field, bridge, sent, log } = await openChat('/chats/demo/s1', { api: { ...api, '/projects/demo/sessions/s1': () => ({ ...slack, history }) } });
  await field.fill('Written before');
  bridge.online = false;
  await bridge.ws.close();
  await page.getByText('Not connected').waitFor();
  assert.equal(await page.getByRole('button', { name: 'Send' }).isDisabled(), true);
  await field.press('Enter');
  assert.equal(await field.inputValue(), 'Written before');
  assert.deepEqual(sent, []);
  history.push(said('assistant', 'Done meanwhile'));
  bridge.online = true;
  await log.getByText('Done meanwhile').waitFor();
  await page.getByText('Not connected').waitFor({ state: 'detached' });
  assert.equal(await field.inputValue(), 'Written before');
  assert.equal(bridge.sockets, 2);
  await page.context().close();
});

test('Refresh keeps the connection', async () => {
  const { page, bridge } = await openChat();
  await page.getByRole('button', { name: 'Refresh' }).click();
  await page.locator('button[aria-busy]').waitFor({ state: 'detached' });
  assert.equal(bridge.sockets, 1);
  await page.context().close();
});

test('it says why messages can\'t be sent, and the history can still be read', async () => {
  for (const [bridge, title, detail] of [
    [{ enabled: false }, 'You can\'t send messages from this page yet'],
    [{ enabled: true, listening: false, last_error: 'port in use' }, 'You can\'t send messages from this page right now', 'port in use'],
  ]) {
    const page = await app.open('/chats/demo/s1', { api: { ...api, '/status': { bridge } } });
    await page.getByText(title).waitFor();
    await page.getByText('The lock is held.').waitFor();
    assert.equal(await page.getByRole('textbox').count(), 0);
    if (detail) {
      await page.getByText('Details').click();
      await page.getByText(detail).waitFor();
    }
    await page.context().close();
  }
});

test('a chat that is gone says so instead of showing another one', async () => {
  const page = await app.open('/chats/demo/old', { api: { ...api, '/projects/demo/sessions/old': refusal(404, 'session not found') } });
  await page.getByText('cc-connect can\'t find this').waitFor();
  assert.equal(await page.getByText('The lock is held.').count(), 0);
  await page.context().close();
});

test('single line breaks of an answer stay, also in lists and next to bold text, but not in code', async () => {
  const { page, emit, log } = await openChat();
  emit({ type: 'reply', content: '**Project:** demo\nMode: default\n\n- one\n  two\n\n```\na\nb\n```' });
  await log.getByText('Mode: default').waitFor();
  assert.equal(await log.locator('p', { hasText: 'Mode: default' }).innerText(), 'Project: demo\nMode: default');
  assert.equal(await log.locator('li').innerText(), 'one\ntwo');
  assert.equal(await log.locator('pre').innerText(), 'a\nb\n');
  assert.equal(await log.locator('pre br').count(), 0);
  await page.context().close();
});

test('code and wide tables scroll by themselves on a phone, and code can be copied', async () => {
  const code = `const line = '${'x'.repeat(200)}';`;
  const wide = `| ${'a | '.repeat(12)}\n|${' --- |'.repeat(12)}\n| ${'long words | '.repeat(12)}`;
  const { page, log } = await openChat('/chats/demo/s1', {
    ...phone,
    api: { ...api, '/projects/demo/sessions/s1': { ...slack, history: [said('assistant', `\`\`\`js\n${code}\n\`\`\`\n\n${wide}`)] } },
    prepare: (p) => p.addInitScript(() => { navigator.clipboard.writeText = async (text) => { window.copied = text; }; }),
  });
  assert.equal(await log.evaluate((el) => el.scrollWidth <= el.clientWidth), true);
  await log.getByRole('button', { name: 'Copy' }).first().click();
  await log.getByRole('button', { name: 'Copied' }).waitFor();
  assert.equal(await page.evaluate(() => window.copied), code);
  await page.context().close();
});

test('on a phone Enter starts a new line, and the button sends', async () => {
  const { page, field, sent } = await openChat('/chats/demo/s1', phone);
  await field.tap();
  await page.keyboard.type('One');
  await page.keyboard.press('Enter');
  await page.keyboard.type('Two');
  assert.deepEqual(sent, []);
  await page.getByRole('button', { name: 'Send' }).tap();
  await page.waitForTimeout(100);
  assert.deepEqual(contents(sent), ['One\nTwo']);
  await page.context().close();
});
