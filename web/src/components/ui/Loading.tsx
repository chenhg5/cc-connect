import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';

/**
 * A message that is being typed. It appears only after a short delay, so a fast answer doesn't make the page flicker.
 */
export function Loading({ className }: { className?: string }) {
  const { t } = useTranslation();
  return (
    <div role="status" className={cn('loading flex flex-col items-center justify-center gap-2.5 py-16 text-ui text-ink-2', className)}>
      <TypingBubble />
      {t('common.loading')}
    </div>
  );
}

/** Three dots in a speech bubble that hop one after the other. */
export function TypingBubble() {
  return (
    <span aria-hidden="true" className="typing-bubble">
      <span />
      <span />
      <span />
    </span>
  );
}
