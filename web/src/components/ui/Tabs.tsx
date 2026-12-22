import { useId, useLayoutEffect, useRef } from 'react';
import type { KeyboardEvent, ReactNode, RefObject } from 'react';
import { moveHighlight } from '@/lib/listbox';
import { cn } from '@/lib/utils';
import { Marker } from './Marker';

interface TabsProps<T extends string> {
  /** What the tabs are for. Not shown. */
  label: string;
  tabs: { key: T; label: string }[];
  value: T;
  onChange: (key: T) => void;
  /** What the selected tab shows. */
  children: ReactNode;
  /** For the content. */
  className?: string;
}

export const tabRowClass = 'relative mb-6 flex gap-5 overflow-x-auto border-b border-line [scrollbar-width:none]';
export const tabClass = (selected: boolean) => cn(
  'relative isolate flex h-11 shrink-0 items-center whitespace-nowrap text-sm -outline-offset-2 transition-colors duration-150 md:h-9',
  // The tap area takes half of the gap on both sides, for short names.
  'after:absolute after:-inset-x-2.5 after:inset-y-0 last:after:right-0 md:after:hidden',
  selected ? 'font-medium text-ink' : 'text-ink-2 hover:text-ink',
);
export const tabMarkerClass = '!top-auto h-0.5 !rounded-none bg-accent';

/**
 * Keeps a tab in sight when its row is too narrow for all of them, also after the window has changed size:
 * the focused one, else the selected one. Only the row scrolls, and the focus stays where it is.
 */
export function useTabInView(row: RefObject<HTMLElement | null>, selected: string) {
  useLayoutEffect(() => {
    const el = row.current!;
    const show = () => {
      const focused = el.contains(document.activeElement) ? document.activeElement : null;
      const tab = focused ?? el.querySelector('[aria-selected="true"], [aria-current="page"]');
      if (!tab || el.scrollWidth <= el.clientWidth) return;
      const [a, b] = [el.getBoundingClientRect(), tab.getBoundingClientRect()];
      if (b.left < a.left || b.right > a.right) el.scrollLeft += (b.left + b.right - a.left - a.right) / 2;
    };
    const observer = new ResizeObserver(show);
    observer.observe(el);
    show();
    return () => observer.disconnect();
  }, [row, selected]);
}

/** Tabs with their content. The arrow keys move between them, and a row that is too long scrolls sideways. */
export function Tabs<T extends string>({ label, tabs, value, onChange, children, className }: TabsProps<T>) {
  const id = useId();
  const listRef = useRef<HTMLDivElement>(null);
  useTabInView(listRef, value);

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
        className={tabRowClass}
      >
        {tabs.map(({ key, label: name }, i) => {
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
              className={tabClass(selected)}
            >
              {selected && <Marker group={id} className={tabMarkerClass} />}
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
