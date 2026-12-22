import { useEffect, useState, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { ArrowClockwiseIcon, CaretLeftIcon } from '@phosphor-icons/react';
import { refreshAll } from '@/lib/refresh';
import { cn } from '@/lib/utils';

interface PageProps {
  title: string;
  /** Says more about what the title names. */
  subtitle?: string;
  /** Where Back leads on a phone. The sidebar does that job in a wider window. */
  back?: string;
  /** The page's main buttons, at the right of the title. */
  actions?: ReactNode;
  /** The content fills the height and scrolls by itself. */
  fill?: boolean;
  /** For the content. */
  className?: string;
  children: ReactNode;
}

// On phones the buttons are 36px high, and an area of at least 44px takes the tap.
const actionsClass = cn(
  '[&_button]:relative [&_button]:h-9 [&_button]:min-w-11 md:[&_button]:h-8 md:[&_button]:min-w-0',
  '[&_button]:after:absolute [&_button]:after:-inset-x-px [&_button]:after:-inset-y-[5px] md:[&_button]:after:hidden',
);

/** A page: a bar with its title and actions, and the content below it. */
export default function Page({ title, subtitle, back, actions, fill, className, children }: PageProps) {
  const { t } = useTranslation();

  useEffect(() => { document.title = `${title} - CC-Connect`; }, [title]);

  return (
    <>
      <header className={cn('flex h-[52px] shrink-0 items-center gap-2 border-b border-line pl-4 md:px-8', actions ? 'pr-4' : 'pr-1')}>
        {back && (
          <Link
            to={back}
            aria-label={t('common.back')}
            className="-ml-3 flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-ink-2 active:bg-press md:hidden"
          >
            <CaretLeftIcon size={22} />
          </Link>
        )}
        <div className="min-w-0 flex-1">
          <h1 tabIndex={-1} className={cn('truncate font-semibold outline-none md:text-base', back ? 'text-base' : 'text-xl', subtitle && '!leading-5')}>{title}</h1>
          {subtitle && <p className="truncate text-xs text-ink-2">{subtitle}</p>}
        </div>
        <RefreshButton />
        {actions && <div className={cn('flex shrink-0 items-center gap-2', actionsClass)}>{actions}</div>}
      </header>
      <div className={cn(
        'enter min-h-0 flex-1 px-4 md:px-8',
        fill ? 'flex flex-col' : 'overflow-y-auto overscroll-contain py-5 md:py-6',
        className,
      )}>
        {children}
      </div>
    </>
  );
}

// Long enough to see that something happened when the answer comes at once.
const MIN_SPIN_MS = 400;

function RefreshButton() {
  const { t } = useTranslation();
  // Pressing again is allowed, in case an answer never comes.
  const [running, setRunning] = useState(0);
  const busy = running > 0;
  // The arrow finishes its turn, so it never jumps back.
  const [turning, setTurning] = useState(false);

  const refresh = async () => {
    setRunning((n) => n + 1);
    setTurning(true);
    await Promise.all([refreshAll(), new Promise((resolve) => setTimeout(resolve, MIN_SPIN_MS))]);
    setRunning((n) => n - 1);
  };

  return (
    <button
      type="button"
      onClick={refresh}
      aria-label={t('common.refresh')}
      aria-busy={busy || undefined}
      className="flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-ink-2 transition-colors duration-100 hover:bg-hover hover:text-ink active:bg-press md:h-8 md:w-8"
    >
      <ArrowClockwiseIcon
        size={18}
        className={cn(turning && 'animate-spin')}
        onAnimationIteration={() => { if (!busy) setTurning(false); }}
      />
    </button>
  );
}
