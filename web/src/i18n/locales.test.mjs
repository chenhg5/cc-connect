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

// "3 chats" takes a different number of forms in each language: chats_one, chats_other and so on.
const FORM = /_(zero|one|two|few|many|other)$/;

/** Every text, with the forms of a counted one listed after its name. */
function texts(code) {
  const found = {};
  for (const path of leafPaths(readLocale(code))) {
    const form = path.match(FORM)?.[1];
    const forms = found[path.replace(FORM, '')] ??= [];
    if (form) forms.push(form);
  }
  return found;
}

test('all seven locales share leaf keys and name the five places', () => {
  const expected = texts('en');
  for (const code of ['en', 'zh', 'zh-TW', 'ja', 'ko', 'es', 'ru']) {
    const locale = readLocale(code);
    const found = texts(code);
    assert.deepEqual(Object.keys(found).sort(), Object.keys(expected).sort(), code);
    const needed = new Intl.PluralRules(code).resolvedOptions().pluralCategories.sort();
    for (const [name, forms] of Object.entries(found)) {
      if (expected[name].length) assert.deepEqual(forms.sort(), needed, `${code} ${name}`);
    }
    for (const key of ['home', 'chats', 'schedule', 'projects', 'settings']) {
      assert.equal(typeof locale.nav[key], 'string', `${code} nav.${key}`);
      assert.ok(locale.nav[key].trim(), `${code} nav.${key} is empty`);
    }
  }
});
