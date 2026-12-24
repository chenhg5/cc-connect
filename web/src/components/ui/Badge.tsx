import type { ReactNode } from 'react';
import { cn } from '@/lib/utils';

/** A word that says what kind of thing this is. */
export function Badge({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <span className={cn('inline-flex h-5 shrink-0 items-center whitespace-nowrap rounded bg-selected px-1.5 text-xs font-medium text-ink-2', className)}>
      {children}
    </span>
  );
}
