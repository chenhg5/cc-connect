export interface LatestLoadGuard {
  begin(): number;
  isCurrent(token: number): boolean;
}

export function createLatestLoadGuard(): LatestLoadGuard;

export function runLatestLoad<T>(
  guard: LatestLoadGuard,
  load: () => Promise<T>,
  apply: (result: T) => void,
): Promise<boolean>;
