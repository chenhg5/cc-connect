import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { after, before, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createInstance } from 'i18next';
import { createElement as h } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';
import { MemoryRouter } from 'react-router-dom';
import { createServer } from 'vite';

const i18n = createInstance();
let server, App, LoadError;

before(async () => {
  const en = JSON.parse(readFileSync(new URL('./i18n/locales/en.json', import.meta.url), 'utf8'));
  await i18n.init({ lng: 'en', showSupportNotice: false, resources: { en: { translation: en } } });
  server = await createServer({
    root: fileURLToPath(new URL('../', import.meta.url)),
    // Use the same React Router module and context as Node's MemoryRouter.
    ssr: { resolve: { externalConditions: ['node', 'module-sync'] } },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    optimizeDeps: { noDiscovery: true, include: [] },
    appType: 'custom',
    logLevel: 'silent',
  });
  const { useAuthStore } = await server.ssrLoadModule('/src/store/auth.ts');
  // Server rendering reads the store's initial state.
  useAuthStore.getInitialState().isAuthenticated = true;
  App = (await server.ssrLoadModule('/src/App.tsx')).default;
  ({ LoadError } = await server.ssrLoadModule('/src/components/ui/index.ts'));
});

after(async () => { await server?.close(); });

const render = (element, path = '/') =>
  renderToStaticMarkup(h(I18nextProvider, { i18n }, h(MemoryRouter, { initialEntries: [path] }, element)));

test('an unknown address shows a not-found page with a way back', () => {
  const html = render(h(App), '/no/such/page');
  assert.match(html, /Page not found/);
  assert.match(html, /<a [^>]*href="\/"[^>]*>Go to the dashboard<\/a>/);
});

test('a load failure explains itself and keeps the raw error under Details', () => {
  const html = render(h(LoadError, { error: new TypeError('Failed to fetch'), onRetry() {} }));
  assert.match(html, /role="alert"/);
  const [message, details] = html.split('<details');
  assert.match(message, /reach cc-connect/);
  assert.match(message, /Retry/);
  assert.doesNotMatch(message, /Failed to fetch/);
  assert.match(details, /Failed to fetch/);
});
