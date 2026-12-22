import { useId, useRef, useState } from 'react';
import type { KeyboardEvent, ReactNode } from 'react';
import { DotsThreeIcon } from '@phosphor-icons/react';
import { usePopupPlacement } from '@/hooks/usePopupPlacement';
import { findByText, moveHighlight } from '@/lib/listbox';
import { cn } from '@/lib/utils';

export interface MenuItem {
  label: string;
  icon?: ReactNode;
  onSelect: () => void;
  /** For something that can't be undone. */
  danger?: boolean;
  /** Only on phones, where the button for it doesn't fit beside the menu. */
  phoneOnly?: boolean;
  /** Can't be chosen now. It keeps its place in the list, also for the keyboard. */
  disabled?: boolean;
}

interface MenuProps {
  /** What the actions are for, such as "More actions: Morning". */
  label: string;
  items: MenuItem[];
}

/** A button with three dots that opens a list of actions. The focus moves into the list and back to the button. */
export function Menu({ label, items }: MenuProps) {
  const id = useId();
  const buttonRef = useRef<HTMLButtonElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  usePopupPlacement(buttonRef, listRef, open, 'end');

  const shown = () => [...(listRef.current?.querySelectorAll<HTMLElement>('[role=menuitem]') ?? [])]
    .filter((item) => item.getClientRects().length > 0);

  const close = () => {
    listRef.current?.hidePopover();
    buttonRef.current?.focus();
  };

  const openAt = (end: 'first' | 'last') => {
    listRef.current?.showPopover();
    const all = shown();
    all[end === 'first' ? 0 : all.length - 1]?.focus();
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.nativeEvent.isComposing || e.metaKey || e.ctrlKey || e.altKey) return;
    const all = shown();
    const at = all.indexOf(document.activeElement as HTMLElement);
    if (e.key === 'Tab') {
      // Goes on from the button.
      close();
      return;
    }
    const next = e.key.length === 1 && e.key !== ' '
      ? findByText(all.map((item) => item.innerText), e.key, at)
      : moveHighlight(e.key, at, all.length);
    if (next === null || next < 0) return;
    e.preventDefault();
    all[next].focus();
  };

  return (
    <>
      <button
        ref={buttonRef}
        type="button"
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={id}
        popoverTarget={id}
        onKeyDown={(e) => {
          if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
          e.preventDefault();
          openAt(e.key === 'ArrowDown' ? 'first' : 'last');
        }}
        className={cn(
          'flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-ink-2 transition-colors duration-100 hover:bg-hover hover:text-ink active:bg-press md:h-7 md:w-7',
          open && 'bg-press text-ink',
        )}
      >
        <DotsThreeIcon size={18} weight="bold" />
      </button>
      <div
        ref={listRef}
        id={id}
        popover="auto"
        role="menu"
        aria-label={label}
        onKeyDown={onKeyDown}
        onToggle={(e) => {
          const isOpen = e.newState === 'open';
          setOpen(isOpen);
          if (isOpen && !listRef.current?.contains(document.activeElement)) shown()[0]?.focus();
        }}
        className={cn('popup min-w-40 overflow-auto rounded-lg bg-menu p-1 text-ink shadow-pop', !open && 'opacity-0')}
      >
        {items.map((item) => (
          <button
            key={item.label}
            type="button"
            role="menuitem"
            tabIndex={-1}
            onMouseMove={(e) => { if (e.movementX || e.movementY) e.currentTarget.focus(); }}
            aria-disabled={item.disabled || undefined}
            onClick={() => {
              if (item.disabled) return;
              close();
              item.onSelect();
            }}
            className={cn(
              'flex h-11 w-full items-center gap-2.5 rounded-md px-3 text-left text-base outline-none focus:bg-selected md:h-7 md:px-2 md:text-ui',
              item.danger && 'text-bad',
              item.phoneOnly && 'md:hidden',
              item.disabled && 'cursor-default opacity-45',
            )}
          >
            {item.icon}
            {item.label}
          </button>
        ))}
      </div>
    </>
  );
}
