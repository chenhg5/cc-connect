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

test('an action points at the input only when that was refused', () => {
  for (const status of [400, 409, 422]) assert.equal(actionErrorKey(answered(status)), 'errors.rejected');
  for (const status of [405, 500, 501, 503]) assert.equal(actionErrorKey(answered(status)), 'errors.server');
  assert.equal(actionErrorKey(new TypeError('Failed to fetch')), 'errors.unreachable');
});

test('missing rights, a missing item and too many requests have their own advice', () => {
  for (const key of [errorMessageKey, actionErrorKey]) {
    assert.equal(key(answered(403)), 'errors.forbidden');
    assert.equal(key(answered(404)), 'errors.notFound');
    assert.equal(key(answered(429)), 'errors.tooMany');
  }
});

test('a problem that cc-connect reports as text does not count as unreachable', () => {
  assert.equal(actionErrorKey('app was not approved'), 'errors.server');
});

test('the details are the original text, and empty when there is none', () => {
  assert.equal(errorDetail(answered(400)), 'failed');
  assert.equal(errorDetail('plain text'), 'plain text');
  assert.equal(errorDetail(undefined), '');
});
