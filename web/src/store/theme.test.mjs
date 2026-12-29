import assert from 'node:assert/strict';
import { after, before, beforeEach, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createServer } from 'vite';

let server, store, saved, classes, deviceDark, listeners;

before(async () => {
  server = await createServer({
    root: fileURLToPath(new URL('../../', import.meta.url)),
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    optimizeDeps: { noDiscovery: true, include: [] },
    appType: 'custom',
    logLevel: 'silent',
  });
  globalThis.localStorage = {
    getItem: (key) => saved.get(key) ?? null,
    setItem: (key, value) => saved.set(key, value),
  };
  globalThis.window = {
    matchMedia: () => ({ get matches() { return deviceDark; }, addEventListener: (_, fn) => listeners.push(fn) }),
  };
  globalThis.document = {
    documentElement: { classList: { toggle: (name, on) => (on ? classes.add(name) : classes.delete(name)) } },
  };
  store = (await server.ssrLoadModule('/src/store/theme.ts')).useThemeStore;
});

after(async () => {
  await server?.close();
  delete globalThis.localStorage;
  delete globalThis.window;
  delete globalThis.document;
});

beforeEach(() => {
  saved = new Map();
  classes = new Set();
  listeners = [];
  deviceDark = false;
});

function changeDevice(dark) {
  deviceDark = dark;
  for (const fn of listeners) fn();
}

test('a new visitor gets the device theme, and it follows the device', () => {
  deviceDark = true;
  store.getState().init();
  assert.equal(store.getState().theme, 'system');
  assert.ok(classes.has('dark'));
  changeDevice(false);
  assert.equal(store.getState().resolved, 'light');
  assert.ok(!classes.has('dark'));
  assert.equal(saved.size, 0);
});

test('a saved choice wins over the device', () => {
  saved.set('cc_theme', 'dark');
  store.getState().init();
  assert.equal(store.getState().theme, 'dark');
  changeDevice(false);
  assert.ok(classes.has('dark'));
});

test('an unknown saved value falls back to the device theme', () => {
  saved.set('cc_theme', 'sepia');
  store.getState().init();
  assert.equal(store.getState().theme, 'system');
});

test('choosing a theme saves and applies it', () => {
  store.getState().init();
  store.getState().setTheme('dark');
  assert.equal(saved.get('cc_theme'), 'dark');
  assert.ok(classes.has('dark'));
});
