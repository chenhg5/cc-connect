import assert from 'node:assert/strict';
import { test } from 'node:test';
import { chatTitle, messagePreview } from './chatText.js';

test('a chat without a name is called after who it is with', () => {
  assert.equal(chatTitle({ id: '1234567890', name: 'Fix it', user_name: 'Mia' }), 'Fix it');
  assert.equal(chatTitle({ id: '1234567890', name: '', user_name: 'Mia', chat_name: '#dev' }), '#dev · Mia');
  assert.equal(chatTitle({ id: '1234567890', name: '' }), '12345678');
});

test('a preview is one short line without Markdown marks', () => {
  assert.equal(messagePreview('## Done\n\n**All** `212` tests\npass'), 'Done All 212 tests pass');
  assert.equal(messagePreview('```go\nx := 1\n```'), 'x := 1');
  assert.equal(messagePreview('issue #12 is snake_case'), 'issue #12 is snake_case');
  assert.equal(messagePreview('one two three', 8), 'one two…');
});
