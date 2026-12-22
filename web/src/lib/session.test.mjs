import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import { createServer } from 'vite';

const webRoot = fileURLToPath(new URL('../../', import.meta.url));
let server;
let sessionTitle;

before(async () => {
  server = await createServer({
    root: webRoot,
    ssr: { resolve: { externalConditions: ['node', 'module-sync'] } },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    optimizeDeps: { noDiscovery: true, include: [] },
    appType: 'custom',
    logLevel: 'silent',
  });
  ({ sessionTitle } = await server.ssrLoadModule('/src/lib/session.ts'));
});

after(async () => { await server?.close(); });

test('explicit session names stay the main title in group and direct chats', () => {
  assert.equal(
    sessionTitle({
      id: 'g1',
      name: 'Release triage',
      chat_name: 'Team',
      user_name: 'Ada',
      chat_type: 'group',
      chat_scope: 'user',
    }),
    'Release triage',
  );
  assert.equal(
    sessionTitle({
      id: 'd1',
      name: '1:1 follow-up',
      chat_name: 'Alice',
      user_name: 'Alice',
      chat_type: 'direct',
    }),
    '1:1 follow-up',
  );
});

test('placeholder names fall back to group and user identity', () => {
  assert.equal(
    sessionTitle({
      id: 'g2',
      name: 'default',
      chat_name: 'Team',
      user_name: 'Ada',
      chat_type: 'group',
      chat_scope: 'user',
    }),
    'Team · Ada',
  );
  assert.equal(
    sessionTitle({
      id: 'd2',
      name: 'session',
      user_name: 'Alice',
      chat_type: 'direct',
    }),
    'Alice',
  );
});

test('two users in one Feishu group produce distinct titles from API fields', () => {
  const base = {
    name: 'default',
    chat_name: '主沟通群',
    chat_type: 'group',
    chat_scope: 'user',
  };
  const alice = sessionTitle({ ...base, id: 's1', user_name: 'Alice' });
  const bob = sessionTitle({ ...base, id: 's2', user_name: 'Bob' });
  assert.equal(alice, '主沟通群 · Alice');
  assert.equal(bob, '主沟通群 · Bob');
  assert.notEqual(alice, bob);

  // Even when display names cannot be resolved, raw opaque IDs stay distinct.
  const rawA = sessionTitle({ ...base, id: 's3', user_name: 'ou_alice' });
  const rawB = sessionTitle({ ...base, id: 's4', user_name: 'ou_bob' });
  assert.equal(rawA, '主沟通群 · ou_alice');
  assert.equal(rawB, '主沟通群 · ou_bob');
  assert.notEqual(rawA, rawB);
});

test('thread-root and shared group sessions use the group name without a user suffix', () => {
  const base = { id: 'g3', name: 'default', chat_name: 'Team', chat_type: 'group' };
  assert.equal(sessionTitle({ ...base, chat_scope: 'group' }), 'Team');
  assert.equal(sessionTitle({ ...base, chat_scope: 'thread' }), 'Team');
});
