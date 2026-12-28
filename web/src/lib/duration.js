const UNITS = [['day', 86400], ['hour', 3600], ['minute', 60]];

/** A length of time in its largest unit, such as "6 days". At least one minute. */
export function formatDuration(seconds, locale) {
  const [unit, size] = UNITS.find(([, length]) => seconds >= length) ?? UNITS[2];
  return new Intl.NumberFormat(locale, { style: 'unit', unit, unitDisplay: 'long' }).format(Math.max(1, Math.floor(seconds / size)));
}
