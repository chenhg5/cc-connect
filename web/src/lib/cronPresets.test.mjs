import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import i18next from 'i18next';
import { CRON_PRESETS, describeCron } from './cronPresets.js';

const languages = ['en', 'zh', 'zh-TW', 'ja', 'ko', 'es', 'ru'];
const resources = Object.fromEntries(languages.map((code) => [
  code,
  { translation: JSON.parse(readFileSync(new URL(`../i18n/locales/${code}.json`, import.meta.url), 'utf8')) },
]));
const i18n = i18next.createInstance();
await i18n.init({ resources, lng: 'en', interpolation: { escapeValue: false } });

test('schedules are described in the selected language', () => {
  assert.equal(describeCron('0 9 * * 1-5', i18n.getFixedT('en')), 'Weekdays at 9:00');
  assert.equal(describeCron('*/5 * * * *', i18n.getFixedT('zh')), '每 5 分钟');
  assert.equal(describeCron('0 */6 * * *', i18n.getFixedT('ru')), 'Каждые 6 ч');
});

test('every preset has a distinct description in every language', () => {
  for (const code of languages) {
    const labels = CRON_PRESETS.map((p) => describeCron(p.expr, i18n.getFixedT(code)));
    assert.equal(new Set(labels).size, CRON_PRESETS.length, code);
    for (const label of labels) assert.doesNotMatch(label, /cron\.presets|\{\{/, code);
  }
});

test('an unknown expression is shown as it is', () => {
  assert.equal(describeCron('7 3 * * 2', i18n.getFixedT('en')), '7 3 * * 2');
});
