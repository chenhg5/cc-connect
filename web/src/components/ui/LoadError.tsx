import { WarningIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { errorMessageKey } from '@/lib/errorMessage';
import { cn } from '@/lib/utils';
import { Button } from './Button';
import { ErrorDetails } from './ErrorNotice';
import { boxClass } from './box';

interface LoadErrorProps {
  error: unknown;
  onRetry: () => void;
  hint?: string;
}

/** Shown instead of content that failed to load, so a failure never looks like an empty list. */
export function LoadError({ error, onRetry, hint }: LoadErrorProps) {
  const { t } = useTranslation();
  return (
    <div role="alert" className={cn(boxClass, 'flex flex-col items-center px-6 py-10 text-center')}>
      <p className="font-medium text-ink">{t('errors.loadTitle')}</p>
      <p className="mt-1 max-w-md text-ui text-ink-2">{t(errorMessageKey(error))}</p>
      {hint && <p className="mt-1 max-w-md text-ui text-ink-2">{hint}</p>}
      <Button variant="secondary" className="mt-4" onClick={onRetry}>
        {t('setup.retry')}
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
    <div className={cn('flex items-center gap-2 border border-line rounded-lg bg-card py-2 pl-4 pr-2 text-ui text-ink-2', className)}>
      <WarningIcon size={16} className="shrink-0 text-warn" />
      <p className="min-w-0 flex-1">{t('errors.stale')}</p>
      <Button variant="secondary" size="sm" onClick={onRetry}>{t('setup.retry')}</Button>
    </div>
  );
}
