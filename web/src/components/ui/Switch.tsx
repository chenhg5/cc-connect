import { useId } from 'react';
import type { ReactNode } from 'react';
import { cn } from '@/lib/utils';

interface SwitchProps {
  checked: boolean;
  onChange: (checked: boolean) => void;
  id?: string;
  disabled?: boolean;
  'aria-label'?: string;
  'aria-describedby'?: string;
}

export function Switch({ checked, onChange, ...props }: SwitchProps) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      onClick={() => onChange(!checked)}
      className={cn(
        'group relative h-[26px] w-11 shrink-0 rounded-full transition-colors duration-150 disabled:opacity-45 md:h-5 md:w-[34px]',
        // A touch target of at least 44px on phones, without changing the layout.
        'after:absolute after:-inset-x-1 after:-inset-y-2.5 md:after:hidden',
        checked ? 'bg-accent' : 'bg-switch-off',
      )}
      {...props}
    >
      <span
        className={cn(
          'absolute left-0.5 top-0.5 h-[22px] w-[22px] rounded-full transition-[transform,width] duration-200 ease-out md:h-4 md:w-4',
          // Pressed, it stretches towards the other side.
          'group-active:w-[26px] md:group-active:w-[19px]',
          checked ? 'translate-x-[18px] bg-accent-on group-active:translate-x-3.5 md:translate-x-3.5 md:group-active:translate-x-[11px]' : 'bg-white',
        )}
      />
    </button>
  );
}

interface SwitchFieldProps {
  label: string;
  hint?: ReactNode;
  checked: boolean;
  onChange: (checked: boolean) => void;
}

/** A settings row: name and hint on the left, switch on the right. Clicking the name also toggles it. */
export function SwitchField({ label, hint, checked, onChange }: SwitchFieldProps) {
  const id = useId();
  return (
    <div className="flex items-center justify-between gap-4">
      <div className="min-w-0">
        <label htmlFor={id} className="block text-sm font-medium text-ink">{label}</label>
        {hint && <p id={`${id}-hint`} className="text-ui text-ink-2">{hint}</p>}
      </div>
      <Switch id={id} aria-describedby={hint ? `${id}-hint` : undefined} checked={checked} onChange={onChange} />
    </div>
  );
}
