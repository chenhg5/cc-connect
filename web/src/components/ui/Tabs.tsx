import { useId, useRef } from 'react';
import type { KeyboardEvent, ReactNode } from 'react';
import type { Icon } from '@phosphor-icons/react';
import { moveHighlight } from '@/lib/listbox';
import { cn } from '@/lib/utils';
import { Marker } from './Marker';

interface TabsProps<T extends string> {
  /** What the tabs are for. Not shown. */
  label: string;
  tabs: { key: T; label: string; icon?: Icon }[];
  value: T;
  onChange: (key: T) => void;
  /** What the selected tab shows. */
  children: ReactNode;
  /** For the content. */
  className?: string;
}

/** Tabs with their content. The arrow keys move between them, and a row that is too long scrolls sideways. */
export function Tabs<T extends string>({ label, tabs, value, onChange, children, className }: TabsProps<T>) {
  const id = useId();
  const listRef = useRef<HTMLDivElement>(null);

  const select = (index: number) => {
    onChange(tabs[index].key);
    const tab = listRef.current?.children[index] as HTMLElement | undefined;
    tab?.focus({ preventScroll: true });
    tab?.scrollIntoView({ block: 'nearest', inline: 'center' });
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    const key = { ArrowRight: 'ArrowDown', ArrowLeft: 'ArrowUp', Home: 'Home', End: 'End' }[e.key];
    const next = key && moveHighlight(key, tabs.findIndex((tab) => tab.key === value), tabs.length);
    if (typeof next !== 'number' || next < 0) return;
    e.preventDefault();
    select(next);
  };

  return (
    <div>
      <div
        ref={listRef}
        role="tablist"
        aria-label={label}
        onKeyDown={onKeyDown}
        className="relative mb-5 flex w-fit max-w-full gap-0.5 overflow-x-auto rounded-xl bg-group p-1 [scrollbar-width:none]"
      >
        {tabs.map(({ key, label: name, icon: TabIcon }, i) => {
          const selected = key === value;
          return (
            <button
              key={key}
              type="button"
              role="tab"
              id={`${id}-${key}`}
              aria-selected={selected}
              aria-controls={selected ? `${id}-panel` : undefined}
              tabIndex={selected ? 0 : -1}
              onClick={() => select(i)}
              className={cn(
                'relative isolate flex h-9 shrink-0 items-center gap-1.5 whitespace-nowrap rounded-md px-3 text-sm font-medium -outline-offset-2 transition-colors duration-150 md:h-7 md:text-ui',
                'after:absolute after:-inset-y-1 after:inset-x-0 md:after:hidden',
                selected ? 'text-ink' : 'text-ink-2 hover:text-ink',
              )}
            >
              {selected && <Marker group={id} className="border border-line bg-control shadow-sm" />}
              {TabIcon && <TabIcon size={16} />}
              {name}
            </button>
          );
        })}
      </div>
      <div key={value} role="tabpanel" id={`${id}-panel`} aria-labelledby={`${id}-${value}`} className={cn('enter', className)}>
        {children}
      </div>
    </div>
  );
}
