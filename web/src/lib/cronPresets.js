/** Common schedules. */
export const CRON_PRESETS = [
  '* * * * *',
  '*/5 * * * *',
  '*/15 * * * *',
  '*/30 * * * *',
  '0 * * * *',
  '0 */2 * * *',
  '0 */6 * * *',
  '0 6 * * *',
  '0 9 * * *',
  '0 12 * * *',
  '0 18 * * *',
  '0 22 * * *',
  '0 9 * * 1-5',
  '0 9 * * 1',
  '0 0 1 * *',
];

const DAYS = ['sun', 'mon', 'tue', 'wed', 'thu', 'fri', 'sat'];

/** A whole number up to `max`, or null. */
function number(field, max) {
  return /^\d{1,2}$/.test(field) && Number(field) <= max ? Number(field) : null;
}

/** The n of a field that means "every n", when n fits evenly into `whole`; else the steps aren't even. */
function step(field, whole) {
  const n = Number(field.match(/^\*\/(\d{1,2})$/)?.[1]);
  return n > 0 && whole % n === 0 ? n : null;
}

/** The days of a day-of-week field, from 0 for Sunday, or null when it isn't a plain list of days and ranges. */
function weekdays(field) {
  const day = (name) => {
    const index = DAYS.indexOf(name.toLowerCase());
    return index >= 0 ? index : number(name, 6);
  };
  const days = new Set();
  for (const part of field.split(',')) {
    const [from, to = from] = part.split('-').map(day);
    if (part.split('-').length > 2 || from === null || to === null || to < from) return null;
    for (let d = from; d <= to; d++) days.add(d);
  }
  return [...days].sort((a, b) => a - b);
}

function dayNames(days, locale) {
  const format = new Intl.DateTimeFormat(locale, { weekday: 'long', timeZone: 'UTC' });
  // 7 January 2024 was a Sunday. Weeks start on Monday here, so Sunday comes last.
  const names = [...days].sort((a, b) => (a || 7) - (b || 7)).map((d) => format.format(Date.UTC(2024, 0, 7 + d)));
  return new Intl.ListFormat(locale, { type: 'conjunction' }).format(names);
}

/** Describes a schedule in the reader's language, or returns the expression itself when that takes more than a few words. */
export function describeCron(expr, t, locale) {
  const fields = expr.trim().split(/\s+/);
  if (fields.length !== 5) return expr;
  const [minute, hour, date, month, weekday] = fields;
  if (month !== '*') return expr;
  const everyDay = date === '*' && weekday === '*';

  if (everyDay && hour === '*') {
    const n = minute === '*' ? 1 : step(minute, 60);
    if (n) return n === 1 ? t('cron.presets.everyMinute') : t('cron.presets.everyMinutes', { n });
    return number(minute, 59) === 0 ? t('cron.presets.everyHour') : expr;
  }
  const m = number(minute, 59);
  const everyHours = step(hour, 24);
  if (everyDay && m === 0 && everyHours) {
    return everyHours === 1 ? t('cron.presets.everyHour') : t('cron.presets.everyHours', { n: everyHours });
  }

  const h = number(hour, 23);
  if (m === null || h === null) return expr;
  const time = `${String(h).padStart(2, '0')}:${String(m).padStart(2, '0')}`;
  if (everyDay) return t('cron.presets.daily', { time });
  if (weekday === '*') {
    const day = number(date, 31);
    return day ? t('cron.presets.monthly', { day, time }) : expr;
  }
  // With both a date and a weekday, a job runs on either of them.
  const days = date === '*' ? weekdays(weekday) : null;
  if (!days) return expr;
  if (days.join() === '1,2,3,4,5') return t('cron.presets.weekdays', { time });
  if (days.length === 7) return t('cron.presets.daily', { time });
  return t('cron.presets.weekly', { days: dayNames(days, locale), time });
}
