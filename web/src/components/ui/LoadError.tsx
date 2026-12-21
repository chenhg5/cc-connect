import { ArrowClockwiseIcon, CloudSlashIcon, WarningIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { errorMessageKey } from '@/lib/errorMessage';
import { cn } from '@/lib/utils';
import { Button } from './Button';
import { ErrorDetails } from './ErrorNotice';

interface LoadErrorProps {
  error: unknown;
  onRetry: () => void;
  hint?: string;
}

/** Shown instead of content that failed to load, so a failure never looks like an empty list. */
export function LoadError({ error, onRetry, hint }: LoadErrorProps) {
  const { t } = useTranslation();
  return (
    <div role="alert" className="flex flex-col items-center py-12 text-center text-sm">
      <CloudSlashIcon size={22} className="mb-3 text-ink-3" />
      <p className="font-medium text-ink">{t('errors.loadTitle')}</p>
      <p className="mt-1 max-w-sm text-ink-2">{t(errorMessageKey(error))}</p>
      {hint && <p className="mt-1 max-w-sm text-ink-2">{hint}</p>}
      <Button variant="secondary" className="mt-4" onClick={onRetry}>
        <ArrowClockwiseIcon size={16} /> {t('setup.retry')}
      </Button>
      <div className="mt-3 max-w-sm">
        <ErrorDetails error={error} />
      </div>
    </div>
  );
}

/** Stays beside content that couldn't be loaded again, for as long as it may be out of date. */
export function StaleNotice({ onRetry, className }: { onRetry: () => void; className?: string }) {
  const { t } = useTranslation();
  return (
    <div className={cn('flex items-center gap-2 rounded-lg bg-group py-2 pl-3 pr-2 text-ui text-ink-2', className)}>
      <WarningIcon size={16} className="shrink-0 text-warn" />
      <p className="min-w-0 flex-1">{t('errors.stale')}</p>
      <Button variant="secondary" size="sm" onClick={onRetry}>{t('setup.retry')}</Button>
    </div>
  );
}
