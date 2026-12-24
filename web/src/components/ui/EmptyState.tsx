import type { ReactNode } from 'react';
import { boxClass } from './box';
import { cn } from '@/lib/utils';

/** In the place of a list that has nothing in it: what is missing, how it gets there, and the button for that. */
export function EmptyState({ title, hint, action }: { title: string; hint?: ReactNode; action?: ReactNode }) {
  return (
    <div className={cn(boxClass, 'flex flex-col items-center px-6 py-10 text-center')}>
      <p className="font-medium">{title}</p>
      {hint && <p className="mt-1 max-w-md text-ui text-ink-2">{hint}</p>}
      {action && <div className="mt-4 flex">{action}</div>}
    </div>
  );
}
