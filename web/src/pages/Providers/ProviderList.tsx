import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, ConfirmDialog, EmptyState, List, LoadError, Loading, Menu, Row, Section, StaleNotice } from '@/components/ui';
import { buttonClass } from '@/components/ui/Button';
import { useLoad } from '@/hooks/useLoad';
import {
  addGlobalProvider, fetchProviderPresets, listGlobalProviders, removeGlobalProvider, updateGlobalProvider,
  type GlobalProvider, type ProviderPreset,
} from '@/api/providers';
import { agentName } from '@/lib/names';
import CCSwitchImport from './CCSwitchImport';
import ProviderForm from './ProviderForm';
import { fromPreset } from './providerConfig';

const agentNames = (agents: string[] = []) => agents.map(agentName).join(', ');

export default function ProviderList() {
  const { t } = useTranslation();
  const own = useLoad(listGlobalProviders);
  const suggested = useLoad(fetchProviderPresets);
  const providers = own.data?.providers || [];
  const names = new Set(providers.map((p) => p.name));
  const [editing, setEditing] = useState<GlobalProvider | null>(null);
  const [deleting, setDeleting] = useState<string | null>(null);
  const [importing, setImporting] = useState(false);

  return (
    <>
      <Section
        title={t('globalProviders.tab.providers')}
        count={providers.length}
        hint={t('globalProviders.subtitle')}
        actions={(
          <>
            <Button variant="secondary" size="sm" onClick={() => setImporting(true)} aria-label={t('globalProviders.importCCSwitch')}>
              <span className="max-md:hidden">{t('globalProviders.importCCSwitch')}</span>
              <span className="md:hidden">{t('globalProviders.importShort')}</span>
            </Button>
            <Button variant="secondary" size="sm" onClick={() => setEditing({ name: '' })}>{t('globalProviders.add')}</Button>
          </>
        )}
      >
        {own.stale && <StaleNotice className="mb-3" onRetry={own.reload} />}
        {!own.data ? (
          own.error === undefined ? <Loading rows={3} /> : <LoadError error={own.error} onRetry={own.reload} />
        ) : providers.length === 0 ? (
          <EmptyState title={t('globalProviders.empty')} hint={t('globalProviders.emptyHint')} />
        ) : (
          <List>
            {providers.map((p) => (
              <Row
                key={p.name}
                title={p.name}
                detail={[p.model, p.base_url].filter(Boolean).join(' · ')}
                meta={<span className="hidden max-w-60 truncate md:block">{agentNames(p.agent_types)}</span>}
                onClick={() => setEditing(p)}
                actions={(
                  <Menu
                    label={t('cron.moreActions', { name: p.name })}
                    items={[
                      { label: t('common.edit'), onSelect: () => setEditing(p) },
                      { label: t('common.delete'), onSelect: () => setDeleting(p.name), danger: true },
                    ]}
                  />
                )}
              />
            ))}
          </List>
        )}
      </Section>

      <Section title={t('globalProviders.tab.presets')} hint={t('globalProviders.presetsHint')}>
        {suggested.stale && <StaleNotice className="mb-3" onRetry={suggested.reload} />}
        {!suggested.data ? (
          suggested.error === undefined
            ? <Loading rows={3} />
            : <LoadError error={suggested.error} hint={t('globalProviders.noPresetsHint')} onRetry={suggested.reload} />
        ) : !suggested.data.providers?.length ? (
          <EmptyState title={t('globalProviders.noPresets')} />
        ) : (
          <List>
            {[...suggested.data.providers].sort((a, b) => a.tier - b.tier).map((preset) => (
              <PresetRow key={preset.name} preset={preset} added={names.has(preset.name)} onAdd={() => setEditing(fromPreset(preset))} />
            ))}
          </List>
        )}
      </Section>

      {editing && (
        <ProviderForm
          provider={editing}
          isNew={!names.has(editing.name)}
          onClose={() => setEditing(null)}
          onSave={async (p) => {
            if (names.has(editing.name)) await updateGlobalProvider(editing.name, p);
            else await addGlobalProvider(p);
            setEditing(null);
            await own.reload();
          }}
        />
      )}
      <ConfirmDialog
        open={deleting !== null}
        title={t('providers.removeTitle')}
        confirmLabel={t('common.delete')}
        danger
        failedTitle={t('errors.delete')}
        onConfirm={async () => { await removeGlobalProvider(deleting!); own.reload(); }}
        onClose={() => setDeleting(null)}
      >
        {t('globalProviders.deleteHint', { name: deleting })}
      </ConfirmDialog>
      {importing && <CCSwitchImport existing={names} onClose={() => setImporting(false)} onImported={own.reload} />}
    </>
  );
}

function PresetRow({ preset, added, onAdd }: { preset: ProviderPreset; added: boolean; onAdd: () => void }) {
  const { t, i18n } = useTranslation();
  const description = (i18n.language.startsWith('zh') && preset.description_zh) || preset.description;
  const name = preset.display_name || preset.name;
  return (
    <Row
      title={name}
      actionsBelow
      actions={(
        <>
          {preset.invite_url && (
            <a href={preset.invite_url} target="_blank" rel="noopener noreferrer" aria-label={`${t('globalProviders.register')}: ${name}`} className={buttonClass('secondary', 'sm')}>
              {t('globalProviders.register')}
            </a>
          )}
          <Button variant="secondary" size="sm" disabled={added} onClick={onAdd} aria-label={`${t(added ? 'globalProviders.added' : 'globalProviders.addPreset')}: ${name}`}>
            {t(added ? 'globalProviders.added' : 'globalProviders.addPreset')}
          </Button>
        </>
      )}
    >
      {description && <p className="line-clamp-2 text-ui text-ink-2">{description}</p>}
      <p className="truncate text-ui text-ink-3">{agentNames(Object.keys(preset.agents || {}))}</p>
    </Row>
  );
}
