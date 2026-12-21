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

interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  label?: ReactNode;
  hint?: ReactNode;
}

export function Input({ label, hint, className, id, ...props }: InputProps) {
  const autoId = useId();
  return (
    <div className="space-y-1.5">
      {label && <label htmlFor={id ?? autoId} className={labelClass}>{label}</label>}
      <input
        id={id ?? autoId}
        aria-describedby={hint ? `${autoId}-hint` : undefined}
        className={cn(fieldClass, fieldHeight, className)}
        {...props}
      />
      {hint && <p id={`${autoId}-hint`} className={hintClass}>{hint}</p>}
    </div>
  );
}

interface TextareaProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  label?: string;
}

export function Textarea({ label, className, id, ...props }: TextareaProps) {
  const autoId = useId();
  return (
    <div className="space-y-1.5">
      {label && <label htmlFor={id ?? autoId} className={labelClass}>{label}</label>}
      <textarea
        id={id ?? autoId}
        className={cn(fieldClass, 'resize-none px-2.5 py-2.5 md:py-1.5', className)}
        {...props}
      />
    </div>
  );
}
