import test from 'node:test';
import assert from 'node:assert/strict';
import { errorMessageKey, loginErrorKey } from './errorMessage.js';

const answered = (status) => Object.assign(new Error('failed'), { status });

test('login blames the token only when the server rejected it', () => {
  assert.equal(loginErrorKey(answered(401)), 'login.invalidToken');
  assert.equal(loginErrorKey(answered(500)), 'errors.server');
  assert.equal(loginErrorKey(new TypeError('Failed to fetch')), 'errors.unreachable');
});

test('a reply that is not from cc-connect counts as unreachable', () => {
  assert.equal(errorMessageKey(new SyntaxError('Unexpected token <')), 'errors.unreachable');
  assert.equal(errorMessageKey(undefined), 'errors.unreachable');
});
