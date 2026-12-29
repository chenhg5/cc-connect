import type { ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { cn } from '@/lib/utils';
import { boxClass } from './box';

interface SectionProps {
  title: string;
  /** How many there are. */
  count?: number;
  /** A sentence about the section, under its title. */
  hint?: ReactNode;
  /** Small buttons or a link at the right of the title. */
  actions?: ReactNode;
  children: ReactNode;
}

/** A part of a page: a title, with its actions at the right, and the content below. */
export function Section({ title, count, hint, actions, children }: SectionProps) {
  return (
    <section className="min-w-0">
      <div className="mb-2.5">
        <div className="flex min-h-9 items-center justify-between gap-3 md:min-h-7">
          <h2 className="min-w-0 text-sm font-semibold">
            {title}
            {!!count && <span aria-hidden="true" className="ml-1.5 font-normal text-ink-3">{count}</span>}
          </h2>
          {actions && <div className="flex shrink-0 items-center gap-2">{actions}</div>}
        </div>
        {hint && <p className="text-ui text-ink-2">{hint}</p>}
      </div>
      {children}
    </section>
  );
}

// On a phone it can be tapped in an area of 44px around the text.
const moreClass = 'relative rounded text-ui text-ink-2 after:absolute after:-inset-x-2 after:-inset-y-3.5 hover:text-ink hover:underline md:after:hidden';

/** The link at the right of a section's title that leads to all of it. */
export function More({ to, children }: { to: string; children: ReactNode }) {
  return <Link to={to} className={moreClass}>{children}</Link>;
}

/** The rows of a section, in one box. */
export function List({ children, className }: { children: ReactNode; className?: string }) {
  return <ul className={cn(boxClass, 'divide-y divide-line', className)}>{children}</ul>;
}

interface RowProps {
  id?: string;
  title: ReactNode;
  /** One line about it. */
  detail?: ReactNode;
  /** A word or two at the right, such as a time. */
  meta?: ReactNode;
  /** In front of the title. */
  start?: ReactNode;
  /** Buttons at the right end. */
  actions?: ReactNode;
  /** Where the row leads; or what a click does. */
  to?: string;
  onClick?: () => void;
  disabled?: boolean;
  /** A lower row, for a long list to choose from. */
  dense?: boolean;
  /** On a phone the actions go below the text, where several words fit. */
  actionsBelow?: boolean;
  /** More lines under the title. */
  children?: ReactNode;
}

// The title is the link or button, and its area covers the row. What else can be pressed lies above it.
const openClass = cn(
  'block max-w-full truncate text-left font-medium outline-none after:absolute after:inset-0 disabled:text-ink-3',
  'focus-visible:after:outline focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-tint',
);

/** One entry of a `List`: a title, a line about it, and at the right what else there is to know or to do. */
export function Row({ id, title, detail, meta, start, actions, to, onClick, disabled, dense, actionsBelow, children }: RowProps) {
  const opens = (to !== undefined || onClick !== undefined) && !disabled;
  return (
    <li id={id} className={cn('relative flex items-center gap-3 px-4', dense ? 'min-h-11 py-1.5' : 'min-h-[60px] py-2.5', actionsBelow && 'max-md:flex-wrap', opens && 'transition-colors duration-100 hover:bg-hover')}>
      {start && <div className="relative z-[1] flex shrink-0">{start}</div>}
      <div className={cn('min-w-0 flex-1', actionsBelow && 'max-md:basis-full')}>
        {to !== undefined ? <Link to={to} className={openClass}>{title}</Link>
          : onClick ? <button type="button" disabled={disabled} onClick={onClick} className={openClass}>{title}</button>
            : <div className="truncate font-medium">{title}</div>}
        {detail && <div className="truncate text-ui text-ink-2">{detail}</div>}
        {children}
      </div>
      {meta && <div className="shrink-0 text-right text-ui text-ink-3">{meta}</div>}
      {actions && <div className="relative z-[1] flex shrink-0 items-center gap-2">{actions}</div>}
    </li>
  );
}

const dots = { ok: 'bg-ok', bad: 'bg-bad', off: 'bg-switch-off' };

/** How something is doing: a coloured dot and always the word for it. */
export function Status({ tone, children }: { tone: keyof typeof dots; children: ReactNode }) {
  return (
    <span className="inline-flex items-center gap-1.5 text-ui text-ink-2">
      <span aria-hidden="true" className={cn('h-[7px] w-[7px] shrink-0 rounded-full', dots[tone])} />
      {children}
    </span>
  );
}
