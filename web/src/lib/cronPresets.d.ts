export interface CronPreset {
  expr: string;
  key: string;
  vars?: Record<string, string | number>;
}

export const CRON_PRESETS: CronPreset[];
export function describeCron(expr: string, t: (key: string, vars?: Record<string, string | number>) => string): string;
