import { useId } from 'react';
import type { InputHTMLAttributes, ReactNode, TextareaHTMLAttributes } from 'react';
import { cn } from '@/lib/utils';

/** Shared look of every field. Phones get 16px text, which also stops iOS from zooming in on focus. */
export const fieldClass = cn(
  'w-full rounded-md border border-control-line bg-control text-base text-ink md:text-sm',
  'placeholder:text-ink-3 hover:border-ink-3 disabled:pointer-events-none disabled:opacity-45',
  'focus:border-tint focus:outline focus:outline-2 focus:outline-offset-0 focus:outline-tint/35',
  'aria-[invalid=true]:border-bad',
);
export const fieldHeight = 'h-11 px-2.5 md:h-8';
export const labelClass = 'block text-sm font-medium text-ink md:text-ui';
export const hintClass = 'text-sm text-ink-2 md:text-ui';

/** The hint or, when there is one, the error of a field. */
export function FieldNote({ id, hint, error }: { id: string; hint?: ReactNode; error?: ReactNode }) {
  if (!hint && !error) return null;
  return <p id={id} className={cn(hintClass, error && '!text-bad')}>{error || hint}</p>;
}

interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  label?: ReactNode;
  hint?: ReactNode;
  /** What is wrong with the value. Takes the place of the hint. */
  error?: ReactNode;
}

export function Input({ label, hint, error, className, id, ...props }: InputProps) {
  const autoId = useId();
  return (
    <div className="space-y-1.5">
      {label && <label htmlFor={id ?? autoId} className={labelClass}>{label}</label>}
      <input
        id={id ?? autoId}
        aria-invalid={error ? true : undefined}
        aria-describedby={hint || error ? `${autoId}-hint` : undefined}
        className={cn(fieldClass, fieldHeight, className)}
        {...props}
      />
      <FieldNote id={`${autoId}-hint`} hint={hint} error={error} />
    </div>
  );
}

interface TextareaProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  label?: string;
  error?: ReactNode;
}

export function Textarea({ label, error, className, id, ...props }: TextareaProps) {
  const autoId = useId();
  return (
    <div className="space-y-1.5">
      {label && <label htmlFor={id ?? autoId} className={labelClass}>{label}</label>}
      <textarea
        id={id ?? autoId}
        aria-invalid={error ? true : undefined}
        aria-describedby={error ? `${autoId}-hint` : undefined}
        className={cn(fieldClass, 'block resize-none px-2.5 py-2.5 md:py-1.5', className)}
        {...props}
      />
      <FieldNote id={`${autoId}-hint`} error={error} />
    </div>
  );
}
