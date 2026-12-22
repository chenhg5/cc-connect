/** Common schedules and the translation that describes each one. */
export const CRON_PRESETS = [
  { expr: '* * * * *', key: 'cron.presets.everyMinute' },
  { expr: '*/5 * * * *', key: 'cron.presets.everyMinutes', vars: { n: 5 } },
  { expr: '*/15 * * * *', key: 'cron.presets.everyMinutes', vars: { n: 15 } },
  { expr: '*/30 * * * *', key: 'cron.presets.everyMinutes', vars: { n: 30 } },
  { expr: '0 * * * *', key: 'cron.presets.everyHour' },
  { expr: '0 */2 * * *', key: 'cron.presets.everyHours', vars: { n: 2 } },
  { expr: '0 */6 * * *', key: 'cron.presets.everyHours', vars: { n: 6 } },
  { expr: '0 6 * * *', key: 'cron.presets.daily', vars: { time: '6:00' } },
  { expr: '0 9 * * *', key: 'cron.presets.daily', vars: { time: '9:00' } },
  { expr: '0 12 * * *', key: 'cron.presets.daily', vars: { time: '12:00' } },
  { expr: '0 18 * * *', key: 'cron.presets.daily', vars: { time: '18:00' } },
  { expr: '0 22 * * *', key: 'cron.presets.daily', vars: { time: '22:00' } },
  { expr: '0 9 * * 1-5', key: 'cron.presets.weekdays', vars: { time: '9:00' } },
  { expr: '0 9 * * 1', key: 'cron.presets.mondays', vars: { time: '9:00' } },
  { expr: '0 0 1 * *', key: 'cron.presets.monthlyFirst' },
];

/** Describes a schedule in the reader's language, or returns the expression itself. */
export function describeCron(expr, t) {
  const preset = CRON_PRESETS.find((p) => p.expr === expr);
  return preset ? t(preset.key, preset.vars) : expr;
}
