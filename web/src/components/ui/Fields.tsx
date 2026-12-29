import { createContext, useContext, type ReactNode } from 'react';
import { cn } from '@/lib/utils';
import { boxClass } from './box';

export const labelClass = 'block text-sm font-medium text-ink md:text-ui';
export const hintClass = 'text-sm text-ink-2 md:text-ui';

const InRows = createContext(false);
const rowClass = 'gap-x-8 gap-y-2 px-4 py-3 md:min-h-[60px]';

/** Settings in one box: each field inside is a row with its name at the left and its control at the right. */
export function Fields({ children }: { children: ReactNode }) {
  return <InRows value><div className={cn(boxClass, 'divide-y divide-line')}>{children}</div></InRows>;
}

/** The hint or, when there is one, the error of a field. */
export function FieldNote({ id, hint, error }: { id: string; hint?: ReactNode; error?: ReactNode }) {
  if (!hint && !error) return null;
  return <p id={id} className={cn(hintClass, error && '!text-bad')}>{error || hint}</p>;
}

interface FieldProps {
  label?: ReactNode;
  /** The control that the label belongs to. */
  htmlFor?: string;
  labelId?: string;
  noteId: string;
  hint?: ReactNode;
  error?: ReactNode;
  children: ReactNode;
}

/** A control with its name and hint: above and below it, or beside it in `Fields`. */
export function Field({ label, htmlFor, labelId, noteId, hint, error, children }: FieldProps) {
  const inRows = useContext(InRows);
  const name = label && (htmlFor
    ? <label htmlFor={htmlFor} className={labelClass}>{label}</label>
    : <p id={labelId} className={labelClass}>{label}</p>);
  const note = <FieldNote id={noteId} hint={hint} error={error} />;
  if (!inRows) return <div className="space-y-1.5">{name}{children}{note}</div>;
  return (
    <div className={cn('grid items-center md:grid-cols-[minmax(0,1fr)_280px]', rowClass)}>
      <div className="min-w-0">{name}{note}</div>
      <div className="min-w-0">{children}</div>
    </div>
  );
}

/** A row of `Fields` with something small at the right, such as a switch or a button. */
export function FieldRow({ label, htmlFor, noteId, hint, children }: { label: ReactNode; htmlFor?: string; noteId?: string; hint?: ReactNode; children: ReactNode }) {
  const inRows = useContext(InRows);
  return (
    <div className={cn('flex items-center justify-between', inRows ? rowClass : 'gap-4')}>
      <div className="min-w-0">
        {htmlFor ? <label htmlFor={htmlFor} className={labelClass}>{label}</label> : <p className={labelClass}>{label}</p>}
        {hint && <p id={noteId} className={hintClass}>{hint}</p>}
      </div>
      <div className="flex shrink-0">{children}</div>
    </div>
  );
}
