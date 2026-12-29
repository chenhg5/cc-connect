import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement as h } from 'react';
import { renderToStaticMarkup as render } from 'react-dom/server';
import { createServer } from 'vite';

let server, ErrorNotice, LoadError, Loading;

before(async () => {
  server = await createServer({
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    optimizeDeps: { noDiscovery: true, include: [] },
    appType: 'custom',
    logLevel: 'silent',
  });
  const load = (name) => server.ssrLoadModule(`/src/components/ui/${name}.tsx`);
  ({ ErrorNotice } = await load('ErrorNotice'));
  ({ LoadError } = await load('LoadError'));
  ({ Loading } = await load('Loading'));
});
after(async () => { await server?.close(); });

const error = Object.assign(new Error('open /etc/x: permission denied'), { status: 500 });
const outsideDetails = (html) => html.replace(/<details.*<\/details>/s, '');

test('an error is explained in plain words, with the original text behind Details', () => {
  for (const html of [render(h(ErrorNotice, { title: 'Not saved', error })), render(h(LoadError, { error, onRetry() {} }))]) {
    assert.match(html, /role="alert"/);
    assert.match(html, /errors\.server/);
    assert.match(html, /<details(?![^>]* open)[^>]*>.*permission denied.*<\/details>/s);
    assert.doesNotMatch(outsideDetails(html), /permission denied/);
  }
});

test('a problem without an error object has no Details', () => {
  const html = render(h(ErrorNotice, { title: 'Fill in: Token', message: '' }));
  assert.match(html, /Fill in: Token/);
  assert.doesNotMatch(html, /<details|errors\./);
});

test('an old error is not read out when the page opens', () => {
  assert.doesNotMatch(render(h(ErrorNotice, { title: 'Last run failed', error: 'exit 1', announce: false })), /^<div role=/);
});

test('loading is announced', () => {
  assert.match(render(h(Loading)), /role="status".*common\.loading/s);
});
