export function waitForService(
  maxMs: number,
  options?: {
    fetch?: (url: string) => Promise<{ status: number }>;
    firstDelay?: number;
    interval?: number;
  },
): Promise<boolean>;

export type RestartResult = 'done' | 'rejected' | 'no-answer';

export function restartAndWait(
  restart: () => Promise<unknown>,
  wait: () => Promise<boolean>,
  options?: { accepted?: boolean },
): Promise<RestartResult>;
