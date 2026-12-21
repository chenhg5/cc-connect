import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import type { KeyboardEvent, ReactNode } from 'react';
import { CaretDownIcon, CheckIcon } from '@phosphor-icons/react';
import { cn } from '@/lib/utils';
import { findByText, moveHighlight, placePopup } from '@/lib/listbox';
import { fieldClass, fieldHeight, hintClass, labelClass } from './Input';

export interface SelectOption {
  value: string;
  label: string;
}

interface SelectProps {
  value: string;
  onChange: (value: string) => void;
  options: SelectOption[];
  label?: ReactNode;
  hint?: ReactNode;
  /** Shown while no option matches an empty value. */
  placeholder?: string;
  disabled?: boolean;
  'aria-label'?: string;
}

/**
 * A dropdown that looks the same in every browser. Focus stays on the button while the list is open;
 * the popover attribute puts the list above dialogs and closes it on Escape or an outside click.
 */
export function Select({ value, onChange, options, label, hint, placeholder, disabled, 'aria-label': ariaLabel }: SelectProps) {
  const id = useId();
  const listId = `${id}-list`;
  const buttonRef = useRef<HTMLButtonElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const typed = useRef({ text: '', at: 0 });
  const [open, setOpen] = useState(false);
  // The highlighted option; -1 while nothing is chosen, so leaving the list then changes nothing.
  const [active, setActive] = useState(-1);

  // Keep a saved value the server knows but this page doesn't.
  const items = value && !options.some((o) => o.value === value) ? [...options, { value, label: value }] : options;
  const selected = items.findIndex((o) => o.value === value);

  useLayoutEffect(() => {
    if (!open) return;
    const button = buttonRef.current;
    const list = listRef.current;
    if (!button || !list) return;
    const place = () => {
      const anchor = button.getBoundingClientRect();
      list.style.minWidth = `${anchor.width}px`;
      list.style.maxHeight = '';
      const spot = placePopup(anchor, { width: list.offsetWidth, height: list.offsetHeight }, { width: innerWidth, height: innerHeight });
      list.style.left = `${spot.left}px`;
      list.style.top = `${spot.top}px`;
      if (spot.maxHeight < list.offsetHeight) list.style.maxHeight = `${spot.maxHeight}px`;
    };
    place();
    const onScroll = (e: Event) => { if (e.target !== list) place(); };
    addEventListener('resize', place);
    addEventListener('scroll', onScroll, true);
    return () => {
      removeEventListener('resize', place);
      removeEventListener('scroll', onScroll, true);
    };
  }, [open]);

  useEffect(() => {
    if (open) listRef.current?.children[active]?.scrollIntoView({ block: 'nearest' });
  }, [open, active]);

  const choose = (index: number) => {
    const item = items[index];
    if (item && item.value !== value) onChange(item.value);
  };

  const close = () => {
    listRef.current?.hidePopover();
    buttonRef.current?.focus();
  };

  const onKeyDown = (e: KeyboardEvent) => {
    const { key } = e;
    if (e.nativeEvent.isComposing) return;
    // The toggle event comes later than the change itself, so ask the list instead of the state.
    const open = !!listRef.current?.matches(':popover-open');
    if (open && (key === 'Enter' || key === ' ') && !(key === ' ' && typed.current.text && Date.now() - typed.current.at < 600)) {
      e.preventDefault();
      choose(active);
      close();
      return;
    }
    if (open && key === 'Tab') {
      choose(active);
      listRef.current?.hidePopover();
      return;
    }
    if (!open && (key === 'ArrowDown' || key === 'ArrowUp')) {
      e.preventDefault();
      listRef.current?.showPopover();
      return;
    }
    if (open) {
      const next = moveHighlight(key, active, items.length);
      if (next !== null) {
        e.preventDefault();
        setActive(next);
        return;
      }
    }
    if (key.length === 1 && !e.metaKey && !e.ctrlKey && !e.altKey) {
      const recent = Date.now() - typed.current.at < 600;
      if (key === ' ' && !recent) return;
      e.preventDefault();
      typed.current = { text: recent ? typed.current.text + key : key, at: Date.now() };
      const found = findByText(items.map((o) => o.label), typed.current.text, open ? active : selected);
      if (found < 0) return;
      if (open) setActive(found);
      else choose(found);
    }
  };

  return (
    <div className="space-y-1.5">
      {label && <label htmlFor={id} className={labelClass}>{label}</label>}
      <button
        ref={buttonRef}
        id={id}
        type="button"
        role="combobox"
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={listId}
        aria-activedescendant={open && items[active] ? `${id}-${active}` : undefined}
        aria-describedby={hint ? `${id}-hint` : undefined}
        aria-label={ariaLabel}
        disabled={disabled}
        popoverTarget={listId}
        onClick={() => buttonRef.current?.focus()}
        onKeyDown={onKeyDown}
        className={cn(fieldClass, fieldHeight, 'flex items-center gap-2 text-left', open && 'border-tint')}
      >
        <span className={cn('min-w-0 flex-1 truncate', selected < 0 && 'text-ink-3')}>
          {selected < 0 ? placeholder : items[selected].label}
        </span>
        <CaretDownIcon size={16} className="shrink-0 text-ink-2" aria-hidden />
      </button>
      <div
        ref={listRef}
        id={listId}
        popover="auto"
        role="listbox"
        aria-labelledby={label ? id : undefined}
        aria-label={label ? undefined : ariaLabel}
        onBeforeToggle={(e) => { if (e.newState === 'open') setActive(selected); }}
        onToggle={(e) => setOpen(e.newState === 'open')}
        // Hidden until it has been placed, so it never flashes in the wrong spot.
        className={cn('popup max-h-[264px] overflow-auto rounded-lg bg-menu p-1 text-ink shadow-pop', !open && 'invisible')}
      >
        {items.map((item, i) => (
          <div
            key={item.value}
            id={`${id}-${i}`}
            role="option"
            aria-selected={i === selected}
            // Browsers also send this when the list moves under a still mouse; the keyboard keeps the highlight then.
            onMouseMove={(e) => { if (e.movementX || e.movementY) setActive(i); }}
            onClick={() => { choose(i); close(); }}
            className={cn(
              'flex h-11 cursor-default items-center gap-2 rounded px-3 text-base md:h-7 md:px-2 md:text-ui',
              i === active && 'bg-selected',
            )}
          >
            <span className="flex-1 truncate">{item.label}</span>
            {i === selected && <CheckIcon size={16} className="shrink-0 text-ink-2" aria-hidden />}
          </div>
        ))}
      </div>
      {hint && <p id={`${id}-hint`} className={hintClass}>{hint}</p>}
    </div>
  );
}
