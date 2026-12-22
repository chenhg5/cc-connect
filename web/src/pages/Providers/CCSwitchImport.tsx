import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Checkbox, EmptyState, ErrorNotice, Loading, Modal, ModalFooter, boxClass } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { importCCSwitchProviders, listCCSwitchProviders } from '@/api/providers';
import { cn } from '@/lib/utils';

interface Props {
  /** The names that are taken. */
  existing: Set<string>;
  onClose: () => void;
  onImported: () => void;
}

/** Copies providers from CC-Switch, a program that may run on the same computer as cc-connect. */
export default function CCSwitchImport({ existing, onClose, onImported }: Props) {
  const { t, i18n } = useTranslation();
  const { data, error: loadError } = useLoad(listCCSwitchProviders);
  // cc-connect reports a problem in its answer.
  const failed = loadError !== undefined || data?.available === false;
  const error = loadError ?? data?.error ?? '';
  const providers = (!failed && data?.providers) || [];
  const [left, setLeft] = useState<Set<string>>(new Set());
  const [importing, setImporting] = useState(false);
  const [importError, setImportError] = useState<unknown>(null);
  const [result, setResult] = useState<{ imported: string[]; skipped: string[] } | null>(null);
  const chosen = providers.filter((p) => !existing.has(p.import_name) && !left.has(p.id)).map((p) => p.id);

  const save = async () => {
    setImportError(null);
    setImporting(true);
    try {
      setResult(await importCCSwitchProviders(chosen, i18n.language));
      onImported();
    } catch (e) {
      setImportError(e);
    } finally {
      setImporting(false);
    }
  };

  const choosing = providers.length > 0 && !result;
  return (
    <Modal open onClose={onClose} busy={importing} title={t('globalProviders.ccSwitch.title')}>
      <div className="space-y-4">
        {!data && !failed && <Loading rows={3} />}
        {failed && (
          <ErrorNotice
            title={t('globalProviders.ccSwitch.failed')}
            message={loadError === undefined ? t('globalProviders.ccSwitch.notFound') : undefined}
            error={error}
          />
        )}
        {data && !failed && providers.length === 0 && <EmptyState title={t('globalProviders.ccSwitch.empty')} />}
        {choosing && (
          <>
            <p className="text-ink-2">{t('globalProviders.ccSwitch.hint', { count: providers.length })}</p>
            <ul className={cn(boxClass, 'divide-y divide-line')}>
              {providers.map((p) => {
                const taken = existing.has(p.import_name);
                const note = taken ? t('globalProviders.ccSwitch.exists') : p.is_current && t('globalProviders.ccSwitch.active');
                return (
                  <li key={p.id}>
                    <label className={cn('flex min-h-[60px] items-center gap-3 px-4 py-2.5', taken ? 'text-ink-3' : 'cursor-pointer hover:bg-hover')}>
                      <Checkbox
                        checked={chosen.includes(p.id)}
                        disabled={taken || importing}
                        onChange={() => setLeft((old) => new Set(old.has(p.id) ? [...old].filter((id) => id !== p.id) : [...old, p.id]))}
                      />
                      <span className="min-w-0 flex-1">
                        <span className="block truncate font-medium">{p.name}</span>
                        <span className="block truncate text-ui text-ink-2">{[p.app_type, p.model, p.base_url].filter(Boolean).join(' · ')}</span>
                      </span>
                      {note && <span className="shrink-0 text-ui text-ink-3">{note}</span>}
                    </label>
                  </li>
                );
              })}
            </ul>
          </>
        )}
        {result && (
          <p role="status">{t('globalProviders.ccSwitch.result', { imported: result.imported?.length || 0, skipped: result.skipped?.length || 0 })}</p>
        )}
        {importError !== null && <ErrorNotice title={t('errors.save')} error={importError} />}
        <ModalFooter>
          <Button variant="secondary" disabled={importing} onClick={onClose}>{t(choosing ? 'common.cancel' : 'common.close')}</Button>
          {choosing && (
            <Button onClick={save} disabled={chosen.length === 0} loading={importing}>
              {t('globalProviders.ccSwitch.import', { count: chosen.length })}
            </Button>
          )}
        </ModalFooter>
      </div>
    </Modal>
  );
}
