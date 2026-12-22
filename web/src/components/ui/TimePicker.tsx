import { useEffect, useId, useRef, useState } from 'react';
import type { KeyboardEvent, RefObject } from 'react';
import { ClockIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { usePopupPlacement } from '@/hooks/usePopupPlacement';
import { moveHighlight } from '@/lib/listbox';
import { parseTime } from '@/lib/schedule';
import { cn } from '@/lib/utils';
import { fieldClass, fieldHeight } from './Input';

const two = (n: number) => String(n).padStart(2, '0');
const HOURS = Array.from({ length: 24 }, (_, h) => two(h));
const MINUTES = Array.from({ length: 12 }, (_, m) => two(m * 5));

interface TimePickerProps {
  /** Always a full time, such as 09:30. */
  value: string;
  onChange: (value: string) => void;
  'aria-label': string;
}

/** A time of day to type, or to pick from the lists behind the clock. Text that isn't a time is undone. */
export function TimePicker({ value, onChange, 'aria-label': label }: TimePickerProps) {
  const { t } = useTranslation();
  const id = useId();
  const fieldRef = useRef<HTMLDivElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const popupRef = useRef<HTMLDivElement>(null);
  const hoursRef = useRef<HTMLDivElement>(null);
  const minutesRef = useRef<HTMLDivElement>(null);
  // What is being typed; null while the field shows the value.
  const [draft, setDraft] = useState<string | null>(null);
  const [open, setOpen] = useState(false);
  const [hour, minute] = value.split(':');
  const minutes = MINUTES.includes(minute) ? MINUTES : [...MINUTES, minute].sort();

  usePopupPlacement(fieldRef, popupRef, open);
  useEffect(() => {
    if (open) hoursRef.current?.focus({ preventScroll: true });
  }, [open]);

  const onType = (typed: string) => {
    setDraft(typed);
    // Saved while typing, so that Enter sends it. A lone digit may still become another hour.
    const time = typed.length > 2 ? parseTime(typed) : null;
    if (time && time === typed) onChange(time);
  };

  const finish = () => {
    if (draft === null) return;
    const time = parseTime(draft);
    setDraft(null);
    if (time && time !== value) onChange(time);
  };

  const close = () => {
    popupRef.current?.hidePopover();
    inputRef.current?.focus();
  };

  const onInputKey = (e: KeyboardEvent) => {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      finish();
      popupRef.current?.showPopover();
    }
    if (e.key === 'Enter') finish();
  };

  return (
    <div ref={fieldRef} className="relative">
      <input
        ref={inputRef}
        value={draft ?? value}
        onChange={(e) => onType(e.target.value)}
        onBlur={finish}
        onKeyDown={onInputKey}
        inputMode="numeric"
        autoComplete="off"
        aria-label={label}
        className={cn(fieldClass, fieldHeight, 'pr-11 tabular-nums md:pr-9')}
      />
      <button
        type="button"
        popoverTarget={`${id}-popup`}
        aria-label={t('time.pick')}
        aria-haspopup="dialog"
        aria-expanded={open}
        className="absolute right-0.5 top-0.5 flex h-10 w-10 items-center justify-center rounded text-ink-2 transition-colors duration-100 hover:bg-hover hover:text-ink after:absolute after:-inset-0.5 md:h-7 md:w-7 md:after:hidden"
      >
        <ClockIcon size={16} />
      </button>
      <div
        ref={popupRef}
        id={`${id}-popup`}
        popover="auto"
        role="dialog"
        aria-label={t('time.pick')}
        onToggle={(e) => setOpen(e.newState === 'open')}
        className={cn('popup rounded-lg bg-menu p-1 text-ink shadow-pop', !open && 'invisible')}
      >
        <div className="flex gap-1">
          <Column
            listRef={hoursRef}
            label={t('time.hour')}
            values={HOURS}
            value={hour}
            open={open}
            onChange={(h) => onChange(`${h}:${minute}`)}
            onSide={() => minutesRef.current?.focus()}
            onDone={close}
          />
          <Column
            listRef={minutesRef}
            label={t('time.minute')}
            values={minutes}
            value={minute}
            open={open}
            onChange={(m) => onChange(`${hour}:${m}`)}
            onPicked={close}
            onSide={() => hoursRef.current?.focus()}
            onDone={close}
          />
        </div>
      </div>
    </div>
  );
}

interface ColumnProps {
  listRef: RefObject<HTMLDivElement | null>;
  label: string;
  values: string[];
  value: string;
  open: boolean;
  onChange: (value: string) => void;
  /** After a click on a value. */
  onPicked?: () => void;
  /** To the other column. */
  onSide: () => void;
  onDone: () => void;
}

/** One of the two lists. The arrow keys change the value at once. */
function Column({ listRef, label, values, value, open, onChange, onPicked, onSide, onDone }: ColumnProps) {
  const id = useId();
  const index = values.indexOf(value);
  const wasOpen = useRef(false);

  useEffect(() => {
    // In the middle at first, then only as far as needed.
    if (open) listRef.current?.children[index]?.scrollIntoView({ block: wasOpen.current ? 'nearest' : 'center' });
    wasOpen.current = open;
  }, [open, index, listRef]);

  const onKeyDown = (e: KeyboardEvent) => {
    const next = moveHighlight(e.key, index, values.length);
    if (next !== null) onChange(values[next]);
    else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') onSide();
    else if (e.key === 'Enter' || e.key === ' ') onDone();
    else return;
    e.preventDefault();
  };

  return (
    <div className="min-w-0 flex-1">
      <p id={`${id}-label`} className="flex h-7 items-center justify-center text-xs text-ink-3">{label}</p>
      <div
        ref={listRef}
        role="listbox"
        tabIndex={0}
        aria-labelledby={`${id}-label`}
        aria-activedescendant={index >= 0 ? `${id}-${index}` : undefined}
        onKeyDown={onKeyDown}
        className="group/list h-[220px] overflow-y-auto rounded-md outline-none [scrollbar-width:none] md:h-[196px]"
      >
        {values.map((v, i) => (
          <div
            key={v}
            id={`${id}-${i}`}
            role="option"
            aria-selected={i === index}
            onClick={() => { onChange(v); onPicked?.(); }}
            className={cn(
              'flex h-11 cursor-default items-center justify-center rounded-md text-base tabular-nums md:h-7 md:text-ui',
              i === index ? 'bg-accent font-medium text-accent-on -outline-offset-4 group-focus-visible/list:outline group-focus-visible/list:outline-2 group-focus-visible/list:outline-accent-on' : 'hover:bg-hover',
            )}
          >
            {v}
          </div>
        ))}
      </div>
    </div>
  );
}
