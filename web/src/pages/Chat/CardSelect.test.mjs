import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const options = [{ text: 'Alpha', value: 'act:a' }, { text: 'Beta', value: 'act:b' }];
const api = {
  '/projects/demo/sessions': { sessions: [] },
  '/status': { bridge: { enabled: true, listening: true, port: 1, path: '/bridge/ws', token: 'test' } },
};

/** Opens the chat and shows a card with one select. Returns the select and the actions the page sends. */
async function showCard(place, select) {
  const actions = [];
  let send;
  const page = await app.open('/chats/demo', {
    api,
    waitUntil: 'load',
    prepare: (p) => p.routeWebSocket(/\/bridge\//, (ws) => {
      const card = { type: 'card', session_key: 'bridge:web-admin:demo', reply_ctx: '', card: { elements: [{ type: 'select', options, ...select }] } };
      send = () => ws.send(JSON.stringify(card));
      ws.onMessage((raw) => {
        const message = JSON.parse(raw);
        if (message.type === 'register') ws.send(JSON.stringify({ type: 'register_ack', ok: true }));
        if (message.type === 'message') send();
        if (message.type === 'card_action') actions.push(message.action);
      });
    }),
  });
  const input = page.locator('input[placeholder], textarea').last();
  await page.waitForFunction(() => ![...document.querySelectorAll('input, textarea')].at(-1)?.disabled);
  await input.fill(place === 'panel' ? '/model' : 'hello');
  await input.press('Enter');
  const field = page.getByRole('combobox');
  await field.waitFor();
  return { page, field, actions, list: page.locator('.popup:popover-open') };
}

for (const place of ['message', 'panel']) {
  test(`card in a ${place}: without a first value, the first option is chosen and leaving it sends nothing`, async () => {
    const { page, field, actions, list } = await showCard(place, {});
    assert.equal(await field.innerText(), 'Alpha');
    await field.press('ArrowDown');
    await list.waitFor();
    await field.press('Tab');
    await list.waitFor({ state: 'hidden' });
    await field.press('ArrowDown');
    await list.waitFor();
    await field.press('Enter');
    await list.waitFor({ state: 'hidden' });
    assert.equal(await field.innerText(), 'Alpha');

    await field.press('ArrowDown');
    await list.waitFor();
    await field.press('ArrowDown');
    await field.press('Enter');
    await list.waitFor({ state: 'hidden' });
    assert.equal(await field.innerText(), 'Beta');
    await page.waitForTimeout(100);
    // Only the real change was sent, once.
    assert.deepEqual(actions, ['act:b']);
    await page.context().close();
  });

  test(`card in a ${place}: a first value is shown and choosing it again sends nothing`, async () => {
    const { page, field, actions, list } = await showCard(place, { init_value: 'act:b', placeholder: 'Pick one' });
    assert.equal(await field.innerText(), 'Beta');
    assert.equal(await field.getAttribute('aria-label'), 'Pick one');
    await field.click();
    await list.getByRole('option', { name: 'Beta' }).click();
    await list.waitFor({ state: 'hidden' });
    await field.click();
    await list.getByRole('option', { name: 'Alpha' }).click();
    await page.waitForTimeout(100);
    assert.deepEqual(actions, ['act:a']);
    await page.context().close();
  });
}
