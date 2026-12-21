import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

function readLocale(code) {
  return JSON.parse(readFileSync(new URL(`./locales/${code}.json`, import.meta.url), 'utf8'));
}

function leafPaths(value, path = '') {
  if (value === null || typeof value !== 'object') return [path];
  return Object.entries(value).flatMap(([key, child]) => leafPaths(child, path ? `${path}.${key}` : key));
}

test('all seven locales share leaf keys and name the five places', () => {
  const expected = leafPaths(readLocale('en')).sort();
  for (const code of ['en', 'zh', 'zh-TW', 'ja', 'ko', 'es', 'ru']) {
    const locale = readLocale(code);
    assert.deepEqual(leafPaths(locale).sort(), expected, code);
    for (const key of ['home', 'chats', 'schedule', 'projects', 'settings']) {
      assert.equal(typeof locale.nav[key], 'string', `${code} nav.${key}`);
      assert.ok(locale.nav[key].trim(), `${code} nav.${key} is empty`);
    }
  }
});
