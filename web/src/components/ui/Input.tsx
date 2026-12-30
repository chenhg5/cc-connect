import { useId, useState } from 'react';
import type { InputHTMLAttributes, ReactNode, TextareaHTMLAttributes } from 'react';
import { EyeIcon, EyeSlashIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { IconButton } from './Button';
import { Field } from './Fields';

/** Shared look of every field. Phones get 16px text, which also stops iOS from zooming in on focus. */
export const fieldClass = cn(
  'w-full rounded-md border border-control-line bg-control text-base text-ink md:text-ui',
  'placeholder:text-ink-3 hover:border-ink-3 disabled:pointer-events-none disabled:opacity-45',
  'focus:border-tint focus:outline focus:outline-2 focus:outline-offset-0 focus:outline-tint/35',
  'aria-[invalid=true]:border-bad',
);
export const fieldHeight = 'h-11 px-2.5 md:h-8';

interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  label?: ReactNode;
  hint?: ReactNode;
  /** What is wrong with the value. Takes the place of the hint. */
  error?: ReactNode;
  /** A small button inside the field, at its right end. */
  end?: ReactNode;
}

export function Input({ label, hint, error, end, className, id, ...props }: InputProps) {
  const autoId = useId();
  return (
    <Field label={label} htmlFor={id ?? autoId} noteId={`${autoId}-hint`} hint={hint} error={error}>
      <div className="relative">
        <input
          id={id ?? autoId}
          aria-invalid={error ? true : undefined}
          aria-describedby={hint || error ? `${autoId}-hint` : undefined}
          className={cn(fieldClass, fieldHeight, end && 'pr-11 md:pr-9', className)}
          {...props}
        />
        {end && <div className="absolute inset-y-0 right-0 flex items-center md:right-0.5">{end}</div>}
      </div>
    </Field>
  );
}

/** For a password or key, with a button that shows it. */
export function SecretInput(props: Omit<InputProps, 'type' | 'end'>) {
  const { t } = useTranslation();
  const [shown, setShown] = useState(false);
  return (
    <Input
      autoComplete="off"
      {...props}
      type={shown ? 'text' : 'password'}
      end={(
        <IconButton size="sm" label={t('common.showPassword')} aria-pressed={shown} onClick={() => setShown(!shown)}>
          {shown ? <EyeSlashIcon size={16} /> : <EyeIcon size={16} />}
        </IconButton>
      )}
    />
  );
}

interface TextareaProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  label?: string;
  error?: ReactNode;
}

export function Textarea({ label, error, className, id, ...props }: TextareaProps) {
  const autoId = useId();
  return (
    <Field label={label} htmlFor={id ?? autoId} noteId={`${autoId}-hint`} error={error}>
      <textarea
        id={id ?? autoId}
        aria-invalid={error ? true : undefined}
        aria-describedby={error ? `${autoId}-hint` : undefined}
        className={cn(fieldClass, 'block resize-none px-2.5 py-2.5 md:py-1.5', className)}
        {...props}
      />
    </Field>
  );
}
