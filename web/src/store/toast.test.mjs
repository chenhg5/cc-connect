import assert from 'node:assert/strict';
import { after, before, beforeEach, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createServer } from 'vite';

let server, store, attempt, toast;

before(async () => {
  server = await createServer({
    root: fileURLToPath(new URL('../../', import.meta.url)),
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    optimizeDeps: { noDiscovery: true, include: [] },
    appType: 'custom',
    logLevel: 'silent',
  });
  ({ useToastStore: store, attempt, toast } = await server.ssrLoadModule('/src/store/toast.ts'));
});
after(async () => { await server?.close(); });
beforeEach(() => { store.setState({ items: [] }); });

const texts = () => store.getState().items.map((item) => item.text);

test('a failed action keeps its error, and closing one message leaves the others', async () => {
  toast('Saved');
  assert.equal(await attempt(async () => { throw new Error('disk full'); }, 'Not saved'), false);
  assert.deepEqual(texts(), ['Saved', 'Not saved']);
  assert.equal(store.getState().items[1].error.message, 'disk full');
  store.getState().dismiss(store.getState().items[0].id);
  assert.deepEqual(texts(), ['Not saved']);
});

test('an action that works shows nothing', async () => {
  assert.equal(await attempt(async () => {}, 'Not saved'), true);
  assert.deepEqual(texts(), []);
});

test('an expired sign-in shows nothing, because the login page opens', async () => {
  const error = Object.assign(new Error('Unauthorized'), { status: 401 });
  assert.equal(await attempt(async () => { throw error; }, 'Not saved'), false);
  assert.deepEqual(texts(), []);
});

test('repeating a message shows it once, as a new one', () => {
  toast('Saved');
  const [first] = store.getState().items;
  toast('Saved');
  assert.deepEqual(texts(), ['Saved']);
  assert.notEqual(store.getState().items[0].id, first.id);
});
