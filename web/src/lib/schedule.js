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

const pad = (n) => String(n).padStart(2, '0');

/**
 * What a cron expression means, as the form shows it:
 *
 * - `{ kind: 'minutes', every }` and `{ kind: 'hours', every }`, at even steps from the full hour or from midnight
 * - `{ kind: 'daily' | 'weekdays', time }`
 * - `{ kind: 'weekly', days, time }`, with days from 0 for Sunday
 * - `{ kind: 'monthly', day, time }`
 * - `{ kind: 'custom', expr }` for everything else
 */
export function parseSchedule(expr) {
  const custom = { kind: 'custom', expr };
  const fields = expr.trim().split(/\s+/);
  if (fields.length !== 5) return custom;
  const [minute, hour, date, month, weekday] = fields;
  if (month !== '*') return custom;
  const everyDay = date === '*' && weekday === '*';

  if (everyDay && hour === '*') {
    const every = minute === '*' ? 1 : step(minute, 60);
    if (every) return every === 60 ? { kind: 'hours', every: 1 } : { kind: 'minutes', every };
    return number(minute, 59) === 0 ? { kind: 'hours', every: 1 } : custom;
  }
  const m = number(minute, 59);
  const every = step(hour, 24);
  if (everyDay && m === 0 && every) return every === 24 ? { kind: 'daily', time: '00:00' } : { kind: 'hours', every };

  const h = number(hour, 23);
  if (m === null || h === null) return custom;
  const time = `${pad(h)}:${pad(m)}`;
  if (everyDay) return { kind: 'daily', time };
  if (weekday === '*') {
    const day = number(date, 31);
    return day ? { kind: 'monthly', day, time } : custom;
  }
  // With both a date and a weekday, a job runs on either of them.
  const days = date === '*' ? weekdays(weekday) : null;
  if (!days) return custom;
  if (days.join() === '1,2,3,4,5') return { kind: 'weekdays', time };
  return days.length === 7 ? { kind: 'daily', time } : { kind: 'weekly', days, time };
}

/** The cron expression of what `parseSchedule` returns. */
export function buildCron(schedule) {
  const { kind, every, days, day } = schedule;
  if (kind === 'custom') return schedule.expr.trim();
  if (kind === 'minutes') return every === 1 ? '* * * * *' : `*/${every} * * * *`;
  if (kind === 'hours') return every === 1 ? '0 * * * *' : `0 */${every} * * *`;
  const [hour, minute] = schedule.time.split(':').map(Number);
  const on = { daily: '* * *', weekdays: '* * 1-5', weekly: `* * ${days}`, monthly: `${day} * *` }[kind];
  return `${minute} ${hour} ${on}`;
}

/** Reads a time as people type it: 9, 930, 9:30, 9.30 or 09:30. Returns it as 09:30, or null. */
export function parseTime(text) {
  const [, h, m = '0'] = text.trim().match(/^(\d{1,2})(?:[:.\uff1a ]?(\d{2}))?$/) ?? [];
  return h !== undefined && Number(h) < 24 && Number(m) < 60 ? `${pad(Number(h))}:${pad(Number(m))}` : null;
}

/** The days of the week from Monday, as `{ day, name }` with day 0 for Sunday. */
export function weekdayNames(locale, weekday = 'long') {
  const format = new Intl.DateTimeFormat(locale, { weekday, timeZone: 'UTC' });
  // 7 January 2024 was a Sunday.
  return [1, 2, 3, 4, 5, 6, 0].map((day) => ({ day, name: format.format(Date.UTC(2024, 0, 7 + day)) }));
}

/** Describes a schedule in the reader's language, or returns the expression itself when that takes more than a few words. */
export function describeCron(expr, t, locale) {
  const { kind, every, days, day, time } = parseSchedule(expr);
  switch (kind) {
    case 'minutes': return every === 1 ? t('cron.presets.everyMinute') : t('cron.presets.everyMinutes', { n: every });
    case 'hours': return every === 1 ? t('cron.presets.everyHour') : t('cron.presets.everyHours', { n: every });
    case 'daily': return t('cron.presets.daily', { time });
    case 'weekdays': return t('cron.presets.weekdays', { time });
    case 'weekly': {
      const names = weekdayNames(locale).filter((d) => days.includes(d.day)).map((d) => d.name);
      return t('cron.presets.weekly', { days: new Intl.ListFormat(locale, { type: 'conjunction' }).format(names), time });
    }
    case 'monthly': return t('cron.presets.monthly', { day, time });
    default: return expr;
  }
}
