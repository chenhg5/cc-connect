import { CircleNotchIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';

/** Appears only after a short delay, so a fast answer doesn't make the page flicker. */
export function Loading({ className }: { className?: string }) {
  const { t } = useTranslation();
  return (
    <div role="status" className={cn('loading flex items-center justify-center gap-2 py-16 text-sm text-ink-2', className)}>
      <CircleNotchIcon size={18} className="animate-spin" />
      {t('common.loading')}
    </div>
  );
}
