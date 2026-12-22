import { useId, useRef } from 'react';
import type { KeyboardEvent } from 'react';
import { moveHighlight } from '@/lib/listbox';
import { cn } from '@/lib/utils';
import { labelClass } from './Input';
import { Marker } from './Marker';

interface SegmentedProps<T extends string> {
  label: string;
  value: T;
  onChange: (value: T) => void;
  options: { value: T; label: string }[];
}

/** A choice between a few options that all stay in view. Works like a group of radio buttons. */
export function Segmented<T extends string>({ label, value, onChange, options }: SegmentedProps<T>) {
  const id = useId();
  const ref = useRef<HTMLDivElement>(null);

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    const key = { ArrowRight: 'ArrowDown', ArrowLeft: 'ArrowUp' }[e.key] ?? e.key;
    const next = key.startsWith('Arrow') ? moveHighlight(key, options.findIndex((o) => o.value === value), options.length) : null;
    if (next === null) return;
    e.preventDefault();
    onChange(options[next].value);
    (ref.current?.children[next] as HTMLElement | undefined)?.focus();
  };

  return (
    <div className="space-y-1.5">
      <p id={id} className={labelClass}>{label}</p>
      <div ref={ref} role="radiogroup" aria-labelledby={id} onKeyDown={onKeyDown} className="flex gap-0.5 rounded-lg bg-group p-0.5">
        {options.map((option) => {
          const selected = option.value === value;
          return (
            <button
              key={option.value}
              type="button"
              role="radio"
              aria-checked={selected}
              tabIndex={selected ? 0 : -1}
              onClick={() => onChange(option.value)}
              className={cn(
                'relative isolate h-10 min-w-0 flex-1 truncate rounded-md px-3 text-sm font-medium transition-colors duration-150 md:h-7 md:text-ui',
                selected ? 'text-ink' : 'text-ink-2 hover:text-ink',
              )}
            >
              {selected && <Marker group={id} className="border border-line bg-control shadow-sm dark:border-control-line dark:bg-control-line" />}
              {option.label}
            </button>
          );
        })}
      </div>
    </div>
  );
}
