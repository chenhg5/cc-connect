import type { InputHTMLAttributes } from 'react';
import { CheckIcon } from '@phosphor-icons/react';
import { cn } from '@/lib/utils';

/** A real checkbox with our own look. Put it inside a label. */
export function Checkbox({ className, ...props }: InputHTMLAttributes<HTMLInputElement>) {
  return (
    <span className={cn('relative inline-grid h-5 w-5 shrink-0 md:h-4 md:w-4', className)}>
      <input
        type="checkbox"
        className="peer h-full w-full appearance-none rounded border border-control-line bg-control checked:border-accent checked:bg-accent transition-colors duration-100 disabled:opacity-45"
        {...props}
      />
      <CheckIcon
        className="pointer-events-none absolute inset-0 h-full w-full scale-50 text-accent-on opacity-0 transition duration-150 ease-out peer-checked:scale-100 peer-checked:opacity-100"
      />
    </span>
  );
}
