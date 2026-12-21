import test from 'node:test';
import assert from 'node:assert/strict';
import { actionErrorKey, errorDetail, errorMessageKey, loginErrorKey } from './errorMessage.js';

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

test('an action refused with a 4xx answer points at the input', () => {
  assert.equal(actionErrorKey(answered(400)), 'errors.rejected');
  assert.equal(actionErrorKey(answered(500)), 'errors.server');
  assert.equal(actionErrorKey(new TypeError('Failed to fetch')), 'errors.unreachable');
});

test('the details are the original text, and empty when there is none', () => {
  assert.equal(errorDetail(answered(400)), 'failed');
  assert.equal(errorDetail('plain text'), 'plain text');
  assert.equal(errorDetail(undefined), '');
});
