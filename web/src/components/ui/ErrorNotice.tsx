import { useState } from 'react';
import { CaretRightIcon, CheckIcon, CopyIcon, WarningCircleIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { copyText } from '@/lib/clipboard';
import { actionErrorKey, errorDetail } from '@/lib/errorMessage';
import { cn } from '@/lib/utils';
import { IconButton } from './Button';

/** The original error text, closed until someone asks for it, with a button to copy it. */
export function ErrorDetails({ error, className }: { error: unknown; className?: string }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);
  const detail = errorDetail(error);
  if (!detail) return null;

  const copy = async () => {
    if (!(await copyText(detail))) return;
    setCopied(true);
    setTimeout(() => setCopied(false), 2000);
  };

  return (
    <details className={cn('group/details max-w-full text-left text-ui text-ink-2', className)}>
      <summary className="relative -ml-1 inline-flex min-w-11 h-9 cursor-pointer list-none items-center gap-1 rounded hover:text-ink after:absolute after:inset-x-0 after:-inset-y-1 md:h-7 md:after:hidden [&::-webkit-details-marker]:hidden">
        <CaretRightIcon size={16} className="transition-transform duration-150 group-open/details:rotate-90" />
        {t('errors.details')}
      </summary>
      <div className="mt-1 flex items-start gap-1 rounded-md bg-hover py-1 pl-3 pr-1">
        <p className="max-h-32 min-w-0 flex-1 overflow-y-auto whitespace-pre-wrap break-words py-1 font-mono text-xs text-ink-2">
          {detail}
        </p>
        <IconButton size="sm" label={t(copied ? 'errors.copied' : 'errors.copyDetails')} onClick={copy}>
          {copied ? <CheckIcon size={16} /> : <CopyIcon size={16} />}
        </IconButton>
      </div>
      <span role="status" className="sr-only">{copied ? t('errors.copied') : ''}</span>
    </details>
  );
}

interface ErrorNoticeProps {
  /** What didn't work, such as "This couldn't be saved". */
  title: string;
  /** What to do next. Taken from the error when left out. */
  message?: string;
  error?: unknown;
  /** Off for an error that was already there when the page opened, so it isn't read out at once. */
  announce?: boolean;
  className?: string;
}

/** Says what went wrong and what to do about it. The original text stays behind Details. */
export function ErrorNotice({ title, message, error, announce = true, className }: ErrorNoticeProps) {
  const { t } = useTranslation();
  const next = message ?? t(actionErrorKey(error));
  return (
    <div role={announce ? 'alert' : undefined} className={cn('flex items-start gap-2 text-sm', className)}>
      <WarningCircleIcon size={18} className="mt-px shrink-0 text-bad" />
      <div className="min-w-0 flex-1">
        <p className="font-medium text-ink">{title}</p>
        {next && <p className="mt-0.5 text-ink-2">{next}</p>}
        {error !== undefined && <ErrorDetails error={error} className="mt-1" />}
      </div>
    </div>
  );
}
