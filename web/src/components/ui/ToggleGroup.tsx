import { useId } from 'react';
import { cn } from '@/lib/utils';
import { Field } from './Fields';

interface ToggleGroupProps<T extends string | number> {
  /** Shown above the buttons, or only read out with `aria-label`. */
  label?: string;
  'aria-label'?: string;
  hint?: string;
  options: { value: T; label: string }[];
  values: T[];
  onChange: (values: T[]) => void;
  /** One of them has to stay chosen. */
  required?: boolean;
  /** The buttons share the width of the row. */
  fill?: boolean;
}

/** Any number of a few options, all in view. */
export function ToggleGroup<T extends string | number>({ label, hint, options, values, onChange, required, fill, ...props }: ToggleGroupProps<T>) {
  const id = useId();
  return (
    <Field label={label} labelId={id} noteId={`${id}-hint`} hint={hint}>
      <div role="group" aria-labelledby={label ? id : undefined} aria-label={props['aria-label']} className={cn('flex gap-1', !fill && 'flex-wrap')}>
        {options.map(({ value, label: name }) => {
          const on = values.includes(value);
          const fixed = required && on && values.length === 1;
          return (
            <button
              key={value}
              type="button"
              aria-pressed={on}
              aria-disabled={fixed || undefined}
              onClick={() => { if (!fixed) onChange(options.map((o) => o.value).filter((v) => (v === value ? !on : values.includes(v)))); }}
              className={cn(
                'h-11 truncate rounded-md border text-ui font-medium transition-colors duration-100 md:h-8',
                fill ? 'min-w-0 flex-1' : 'px-3',
                on ? 'border-accent bg-accent text-accent-on' : 'border-control-line bg-control text-ink-2 hover:border-ink-3 hover:text-ink',
              )}
            >
              {name}
            </button>
          );
        })}
      </div>
    </Field>
  );
}
