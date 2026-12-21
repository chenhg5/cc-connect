import { CloudOff, RefreshCw } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { errorMessageKey } from '@/lib/errorMessage';
import { Button } from './Button';

interface LoadErrorProps {
  error: unknown;
  onRetry: () => void;
  hint?: string;
}

/** Shown instead of content that failed to load, so a failure never looks like an empty list. */
export function LoadError({ error, onRetry, hint }: LoadErrorProps) {
  const { t } = useTranslation();
  const detail = error instanceof Error ? error.message : String(error);
  return (
    <div role="alert" className="flex flex-col items-center py-12 text-center text-sm">
      <CloudOff size={32} strokeWidth={1.5} className="mb-3 text-gray-400 dark:text-gray-500" />
      <p className="font-medium text-gray-900 dark:text-white">{t('errors.loadTitle')}</p>
      <p className="mt-1 max-w-sm text-gray-600 dark:text-gray-400">{t(errorMessageKey(error))}</p>
      {hint && <p className="mt-1 max-w-sm text-gray-600 dark:text-gray-400">{hint}</p>}
      <Button variant="secondary" size="sm" className="mt-4" onClick={onRetry}>
        <RefreshCw size={14} /> {t('setup.retry')}
      </Button>
      {detail && (
        <details className="mt-4 max-w-full text-xs text-gray-500 dark:text-gray-400">
          <summary className="cursor-pointer">{t('errors.details')}</summary>
          <p className="mt-2 break-words font-mono">{detail}</p>
        </details>
      )}
    </div>
  );
}
