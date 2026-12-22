import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import i18next from 'i18next';
import { buildCron, describeCron, parseSchedule, parseTime, weekdayNames } from './schedule.js';

const languages = ['en', 'zh', 'zh-TW', 'ja', 'ko', 'es', 'ru'];
const resources = Object.fromEntries(languages.map((code) => [
  code,
  { translation: JSON.parse(readFileSync(new URL(`../i18n/locales/${code}.json`, import.meta.url), 'utf8')) },
]));
const i18n = i18next.createInstance();
await i18n.init({ resources, lng: 'en', interpolation: { escapeValue: false } });

const describe = (expr, code = 'en') => describeCron(expr, i18n.getFixedT(code), code);

test('schedules are described in the selected language', () => {
  for (const [expr, text] of Object.entries({
    '* * * * *': 'Every minute',
    '*/1 * * * *': 'Every minute',
    '*/15 * * * *': 'Every 15 min',
    '0 * * * *': 'Every hour',
    '0 */6 * * *': 'Every 6 hours',
    '5 7 * * *': 'Daily at 07:05',
    '0 9 * * 1-5': 'Weekdays at 09:00',
    '0 9 * * MON-FRI': 'Weekdays at 09:00',
    '17 3 * * 0': 'Every Sunday at 03:17',
    '0 9 * * 0,1,3': 'Every Monday, Wednesday, and Sunday at 09:00',
    '30 8 31 * *': 'Monthly on day 31 at 08:30',
  })) assert.equal(describe(expr), text);
  assert.equal(describe('*/5 * * * *', 'zh'), '每 5 分钟');
  assert.equal(describe('0 9 * * 1', 'zh'), '每星期一 09:00');
  assert.equal(describe('0 */6 * * *', 'ru'), 'Каждые 6 ч');
});

test('a schedule that words would describe wrongly is shown as it is', () => {
  for (const expr of [
    '*/7 * * * *', // Starts again at every full hour.
    '0 */5 * * *',
    '0 9 1 * 1', // On the 1st and on Mondays.
    '0 9 * 1 *',
    '15 * * * *',
    '0 9-17 * * *',
    '0 9 * * 1#2',
    '0 9 * * 5-1',
    '0 9 0 * *',
    '@daily',
    '@every 1h30m',
    'CRON_TZ=UTC 0 9 * * *',
    '',
  ]) assert.equal(describe(expr), expr);
});

test('every kind of schedule has a distinct description in every language', () => {
  const kinds = ['* * * * *', '*/5 * * * *', '0 * * * *', '0 */6 * * *', '0 9 * * *', '0 9 * * 1-5', '0 9 * * 1', '0 9 1 * *'];
  for (const code of languages) {
    const labels = kinds.map((expr) => describe(expr, code));
    assert.equal(new Set(labels).size, kinds.length, code);
    for (const label of labels) assert.doesNotMatch(label, /cron\.presets|\{\{|\*/, code);
  }
});

test('what the form shows leads back to the same expression', () => {
  for (const expr of ['* * * * *', '*/15 * * * *', '0 * * * *', '0 */6 * * *', '5 7 * * *', '30 18 * * 1-5', '17 3 * * 0', '0 9 * * 0,1,3', '30 8 31 * *', '*/7 * * * *', '0 9 1 * 1', '@daily', 'CRON_TZ=UTC 0 9 * * *']) {
    assert.equal(buildCron(parseSchedule(expr)), expr);
  }
  // Other ways to write the same thing.
  for (const [expr, same] of Object.entries({
    '*/1 * * * *': '* * * * *',
    '*/60 * * * *': '0 * * * *',
    '0 */24 * * *': '0 0 * * *',
    '00 09 * * MON-FRI': '0 9 * * 1-5',
    '0 9 * * 0-6': '0 9 * * *',
  })) assert.equal(buildCron(parseSchedule(expr)), same);
});

test('times are read the way people type them', () => {
  for (const [text, time] of Object.entries({
    '9': '09:00', '09:30': '09:30', '9:30': '09:30', '9.30': '09:30', '930': '09:30', '2359': '23:59', ' 7 ': '07:00', '0:05': '00:05', '9：30': '09:30',
    '': null, '24:00': null, '9:60': null, '9:3': null, 'noon': null, '12345': null,
  })) assert.equal(parseTime(text), time, text);
});

test('weeks start on Monday', () => {
  assert.deepEqual(weekdayNames('en', 'short').map(({ day, name }) => `${day} ${name}`), ['1 Mon', '2 Tue', '3 Wed', '4 Thu', '5 Fri', '6 Sat', '0 Sun']);
});
