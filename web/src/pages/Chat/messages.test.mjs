import assert from 'node:assert/strict';
import test from 'node:test';
import { applyFrame, fromHistory, ownMessage, startsNewTime } from './messages.js';

const play = (frames, start = []) => frames.reduce((messages, [frame, handle]) => applyFrame(messages, frame, handle), start);
const brief = (messages) => messages.map(({ content, streaming = false }) => [content, streaming]);

test('a stream grows one message, and the reply finishes it', () => {
  const messages = play([
    [{ type: 'reply_stream', full_text: 'Hel', done: false }],
    [{ type: 'reply_stream', full_text: 'Hello', done: false }],
    [{ type: 'reply', content: 'Hello there' }],
    [{ type: 'reply', content: 'Next' }],
  ]);
  assert.deepEqual(brief(messages), [['Hello there', false], ['Next', false]]);
  assert.equal(new Set(messages.map((m) => m.id)).size, 2);
  assert.deepEqual(brief(play([[{ type: 'reply_stream', full_text: 'All', done: true }]])), [['All', false]]);
});

test('updates and removals find their message by its handle', () => {
  const start = play([
    [{ type: 'preview_start', content: 'One' }, 'a'],
    [{ type: 'preview_start', content: 'Two' }, 'b'],
  ]);
  assert.deepEqual(brief(play([[{ type: 'update_message', preview_handle: 'b', content: 'Two!' }]], start)), [['One', true], ['Two!', true]]);
  assert.deepEqual(brief(play([[{ type: 'delete_message', preview_handle: 'b' }]], start)), [['One', true]]);
  // Without a handle, the message being written is meant.
  assert.deepEqual(brief(play([[{ type: 'update_message', content: 'One!' }]], start)), [['One!', true], ['Two', true]]);
  // An unknown handle belongs to no message here, so all of them stay as they are.
  for (const type of ['update_message', 'delete_message']) {
    assert.equal(applyFrame(start, { type, preview_handle: 'x', content: 'Other' }), start, type);
  }
});

test('the end of a turn ends the writing, and a late update still arrives', () => {
  const messages = play([
    [{ type: 'preview_start', content: 'Dra' }, 'a'],
    [{ type: 'typing_stop' }],
    [{ type: 'update_message', preview_handle: 'a', content: 'Draft' }],
  ]);
  assert.deepEqual(brief(messages), [['Draft', false]]);
});

test('frames that change nothing keep the same list', () => {
  const messages = [ownMessage('Hi')];
  for (const type of ['typing_start', 'typing_stop', 'pong', 'update_message', 'delete_message']) {
    assert.equal(applyFrame(messages, { type }), messages, type);
  }
});

test('a time is shown at the start, after a pause and on a new day', () => {
  const at = (...parts) => ({ timestamp: new Date(2026, 11, ...parts).toISOString() });
  assert.equal(startsNewTime(undefined, at(1, 9, 0)), true);
  assert.equal(startsNewTime(at(1, 9, 0), at(1, 9, 30)), false);
  assert.equal(startsNewTime(at(1, 9, 0), at(1, 9, 31)), true);
  assert.equal(startsNewTime(at(1, 23, 59), at(2, 0, 1)), true);
  assert.equal(startsNewTime(at(1, 9, 0), { timestamp: '0001-01-01T00:00:00Z' }), false);
  assert.equal(startsNewTime(undefined, {}), false);
});

test('a chat without history is empty', () => {
  assert.deepEqual(fromHistory(null), []);
});
