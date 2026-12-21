export const CRON_PRESETS: string[];
export function describeCron(
  expr: string,
  t: (key: string, vars?: Record<string, string | number>) => string,
  locale: string,
): string;
