import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { boxClass } from './box';

const widths = [['34%', '58%'], ['26%', '44%'], ['40%', '52%'], ['30%', '62%'], ['36%', '40%']];

/**
 * The shape of the rows that are still loading, so nothing moves when they arrive.
 * It appears only after a short delay: a fast answer doesn't make the page flicker.
 */
export function Loading({ rows = 5, bare, className }: { rows?: number; /** Without a box, for a dialog. */ bare?: boolean; className?: string }) {
  const { t } = useTranslation();
  return (
    <div role="status" className={cn('loading', !bare && boxClass, !bare && 'divide-y divide-line', className)}>
      <span className="sr-only">{t('common.loading')}</span>
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} aria-hidden="true" className={cn('flex flex-col justify-center gap-2.5', bare ? 'h-11' : 'h-[60px] px-4')}>
          <span className="skeleton" style={{ width: widths[i % widths.length][0] }} />
          <span className="skeleton opacity-60" style={{ width: widths[i % widths.length][1] }} />
        </div>
      ))}
    </div>
  );
}
