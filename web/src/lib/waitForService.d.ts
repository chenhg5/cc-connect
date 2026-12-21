export function waitForService(
  maxMs: number,
  options?: {
    fetch?: (url: string) => Promise<{ status: number }>;
    firstDelay?: number;
    interval?: number;
  },
): Promise<void>;
