import { useEffect, useState, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { ArrowClockwiseIcon, CaretLeftIcon } from '@phosphor-icons/react';
import { IconButton } from '@/components/ui';
import { refreshAll } from '@/lib/refresh';
import { cn } from '@/lib/utils';

/** Every page is set in this column, in the middle of the space beside the sidebar. */
export const columnClass = 'mx-auto w-full max-w-page px-4 md:px-8';
/** For what scrolls: the same space at both sides, so that a scrollbar doesn't move the column. */
export const scrollClass = 'overflow-y-auto overscroll-contain md:[scrollbar-gutter:stable_both-edges]';

interface PageProps {
  title: string;
  /** For the browser's tab, when the title doesn't say where in the page you are. */
  tabTitle?: string;
  /** One line under the title: what the page is for, or more about what the title names. */
  subtitle?: ReactNode;
  /** Where Back leads on a phone. The sidebar does that job in a wider window. */
  back?: string;
  /** At the right of the title: at most one main button. */
  actions?: ReactNode;
  /** The title becomes a bar, and the content fills the height below it and scrolls by itself. */
  fill?: boolean;
  children: ReactNode;
}

// On phones the buttons are 36px high, and an area of at least 44px takes the tap.
const actionsClass = cn(
  '[&>*]:relative [&>*]:h-9 [&>*]:min-w-11 md:[&>*]:h-8 md:[&>*]:min-w-0',
  'max-md:[&>*]:text-sm',
  '[&>*]:after:absolute [&>*]:after:-inset-x-px [&>*]:after:-inset-y-[5px] md:[&>*]:after:hidden',
);

/** The one frame of every page: its title with a line about it, its actions at the right, and the content below. */
export default function Page({ title, tabTitle = title, subtitle, back, actions, fill, children }: PageProps) {
  const { t } = useTranslation();

  useEffect(() => { document.title = `${tabTitle} - CC-Connect`; }, [tabTitle]);

  const titleRow = (
    <div className={cn('flex min-w-0 items-center gap-2', fill ? cn(columnClass, 'h-14') : 'h-11 md:h-8')}>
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
        <h1 tabIndex={-1} className={cn('truncate font-semibold outline-none', fill ? 'text-base leading-5' : 'text-xl')}>{title}</h1>
        {fill && subtitle && <p className="truncate text-xs text-ink-2">{subtitle}</p>}
      </div>
      <div className={cn('flex shrink-0 items-center gap-1', actionsClass)}>
        <RefreshButton />
        {actions}
      </div>
    </div>
  );

  if (fill) {
    return (
      <>
        <div className="shrink-0 border-b border-line">{titleRow}</div>
        <div className="flex min-h-0 flex-1 flex-col">{children}</div>
      </>
    );
  }
  return (
    <div className={cn('min-h-0 flex-1', scrollClass)}>
      <div className={cn(columnClass, 'enter pb-10 pt-4 md:pb-16 md:pt-10')}>
        <header className="mb-6 md:mb-7">
          {titleRow}
          {subtitle && <p className="text-ui text-ink-2 [overflow-wrap:anywhere] md:mt-1">{subtitle}</p>}
        </header>
        <div className="space-y-8">{children}</div>
      </div>
    </div>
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
    <IconButton label={t('common.refresh')} className="last:-mr-[13px] md:last:-mr-[7px]" aria-busy={busy || undefined} onClick={refresh}>
      <ArrowClockwiseIcon
        size={18}
        className={cn(turning && 'animate-spin')}
        onAnimationIteration={() => { if (!busy) setTurning(false); }}
      />
    </IconButton>
  );
}
