import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement as h } from 'react';
import { renderToStaticMarkup as render } from 'react-dom/server';
import { createServer } from 'vite';

let server, Button, Input, SwitchField, Select;

before(async () => {
  server = await createServer({
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    optimizeDeps: { noDiscovery: true, include: [] },
    appType: 'custom',
    logLevel: 'silent',
  });
  const load = (name) => server.ssrLoadModule(`/src/components/ui/${name}.tsx`);
  ({ Button } = await load('Button'));
  ({ Input } = await load('Input'));
  ({ Select } = await load('Select'));
  ({ SwitchField } = await load('Switch'));
});

after(async () => { await server?.close(); });

const attr = (html, tag, name) => html.match(new RegExp(`<${tag}\\b[^>]* ${name}="([^"]*)"`))?.[1];

test('a loading button is disabled and says it is busy', () => {
  const html = render(h(Button, { loading: true }, 'Save'));
  assert.equal(attr(html, 'button', 'disabled'), '');
  assert.equal(attr(html, 'button', 'aria-busy'), 'true');
});

test('a button does not submit a form unless asked to', () => {
  assert.equal(attr(render(h(Button, null, 'Cancel')), 'button', 'type'), 'button');
  assert.equal(attr(render(h(Button, { type: 'submit' }, 'Go')), 'button', 'type'), 'submit');
});

test('an input is tied to its label', () => {
  const html = render(h(Input, { label: 'Name' }));
  assert.ok(attr(html, 'input', 'id'));
  assert.equal(attr(html, 'label', 'for'), attr(html, 'input', 'id'));
  assert.equal(attr(render(h(Input, { label: 'Name', id: 'mine' })), 'label', 'for'), 'mine');
});

test('a switch row exposes its state, name and hint', () => {
  const html = render(h(SwitchField, { label: 'Silent', hint: 'No messages', checked: true, onChange() {} }));
  assert.equal(attr(html, 'button', 'role'), 'switch');
  assert.equal(attr(html, 'button', 'aria-checked'), 'true');
  assert.equal(attr(html, 'label', 'for'), attr(html, 'button', 'id'));
  assert.equal(attr(html, 'p', 'id'), attr(html, 'button', 'aria-describedby'));
});

const options = [{ value: 'a', label: 'Alpha' }, { value: 'b', label: 'Beta' }];

test('a select exposes its label, list and chosen option', () => {
  const html = render(h(Select, { label: 'Agent', value: 'b', options, onChange() {} }));
  assert.equal(attr(html, 'button', 'role'), 'combobox');
  assert.equal(attr(html, 'button', 'aria-expanded'), 'false');
  assert.equal(attr(html, 'label', 'for'), attr(html, 'button', 'id'));
  assert.equal(attr(html, 'button', 'aria-controls'), html.match(/ id="([^"]*-list)"/)[1]);
  const selected = html.match(/<div[^>]*aria-selected="true"[^>]*><span[^>]*>([^<]*)/)[1];
  assert.equal(selected, 'Beta');
});

test('a select keeps a saved value it does not know', () => {
  const html = render(h(Select, { value: 'zed', options, onChange() {} }));
  assert.match(html, /<button.*?>zed<\/span>/);
  assert.equal(html.match(/role="option"/g).length, 3);
});

test('a select shows its placeholder only while nothing is chosen', () => {
  const props = { placeholder: 'Pick one', options, onChange() {} };
  assert.match(render(h(Select, { ...props, value: '' })), /Pick one/);
  assert.doesNotMatch(render(h(Select, { ...props, value: 'a' })), /Pick one/);
});
