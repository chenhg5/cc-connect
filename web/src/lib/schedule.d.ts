export type Schedule =
  | { kind: 'minutes' | 'hours'; every: number }
  | { kind: 'daily' | 'weekdays'; time: string }
  | { kind: 'weekly'; days: number[]; time: string }
  | { kind: 'monthly'; day: number; time: string }
  | { kind: 'custom'; expr: string };

export function parseSchedule(expr: string): Schedule;
export function buildCron(schedule: Schedule): string;
export function parseTime(text: string): string | null;
export function weekdayNames(locale: string, weekday?: 'long' | 'short' | 'narrow'): { day: number; name: string }[];
export function describeCron(
  expr: string,
  t: (key: string, vars?: Record<string, string | number>) => string,
  locale: string,
): string;
