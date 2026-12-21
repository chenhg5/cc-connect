import { ArrowClockwiseIcon, CloudSlashIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { errorMessageKey } from '@/lib/errorMessage';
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
