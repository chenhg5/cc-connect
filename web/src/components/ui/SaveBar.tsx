import { useTranslation } from 'react-i18next';
import { Button } from './Button';

/** Appears at the bottom of a page once something in its form has changed, and stays in view until that is saved. */
export function SaveBar({ changed, saving, onSave, onDiscard }: { changed: boolean; saving: boolean; onSave: () => void; onDiscard: () => void }) {
  const { t } = useTranslation();
  if (!changed) return null;
  return (
    <div role="region" aria-label={t('common.unsaved')} className="enter sticky bottom-3 z-10 flex items-center gap-2 rounded-lg bg-menu py-2 pl-4 pr-2 shadow-pop">
      <p className="min-w-0 flex-1 text-ui text-ink-2">{t('common.unsaved')}</p>
      <Button variant="secondary" disabled={saving} onClick={onDiscard}>{t('common.discard')}</Button>
      <Button loading={saving} onClick={onSave}>{t('common.save')}</Button>
    </div>
  );
}
