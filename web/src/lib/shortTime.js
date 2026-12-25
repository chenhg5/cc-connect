/**
 * A time for a narrow column: the time of day for today, then "Yesterday", then the date.
 * Empty for a missing time, which Go writes as the year 1.
 */
export function shortTime(iso, locale, now = new Date()) {
  const date = new Date(iso || NaN);
  if (Number.isNaN(date.getTime()) || date.getFullYear() < 1971) return '';
  const midnight = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  // Rounded, because a day can have 23 or 25 hours.
  const days = Math.round((midnight(now) - midnight(date)) / 86_400_000);
  if (days === 0) return date.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
  if (days === 1) {
    const word = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }).format(-1, 'day');
    return word.charAt(0).toLocaleUpperCase(locale) + word.slice(1);
  }
  const year = date.getFullYear() === now.getFullYear() ? undefined : 'numeric';
  return date.toLocaleDateString(locale, { day: 'numeric', month: 'short', year });
}

/** The time of a message: the time of day, after the day when that isn't today. */
export function messageTime(iso, locale, now = new Date()) {
  const day = shortTime(iso, locale, now);
  const time = shortTime(iso, locale, new Date(iso || NaN));
  return day === time ? day : `${day} ${time}`;
}
