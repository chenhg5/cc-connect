import { useCallback, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button, ConfirmDialog, EmptyState, ErrorNotice, Input, List, LoadError, Loading, Menu, Modal, ModalFooter, More, Row, SecretInput, Section, Segmented, StaleNotice, Status,
} from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import type { ProjectDetail } from '@/api/projects';
import {
  activateProvider, addProvider, listGlobalProviders, listProviders, removeProvider, saveProviderRefs, type GlobalProvider,
} from '@/api/providers';
import { attempt } from '@/store/toast';

const loadShared = async (signal: AbortSignal) => (await listGlobalProviders(signal)).providers || [];

/** The model providers a project can use: shared ones from the settings, and its own. */
export default function ProjectProviders({ project, reload }: { project: ProjectDetail; reload: () => Promise<boolean> }) {
  const { t } = useTranslation();
  const { name, agent_type: agent } = project;
  const refs = project.provider_refs || [];
  const load = useCallback(async (signal: AbortSignal) => (await listProviders(name, signal)).providers || [], [name]);
  const { data, error, stale, reload: reloadList } = useLoad(load);
  // Loaded apart, so that the project's own list works without it.
  const shared = useLoad(loadShared);
  const [adding, setAdding] = useState(false);
  const [removing, setRemoving] = useState('');

  const reloadAll = async () => { await Promise.all([reload(), reloadList()]); };
  /** Changes one thing: the page shows the new state, or a message says it didn't work. */
  const act = async (action: () => Promise<unknown>, title = t('errors.action')) => {
    if (await attempt(action, title)) await reloadAll();
  };

  if (!data) return error === undefined ? <Loading rows={3} /> : <LoadError error={error} onRetry={reloadList} />;
  const isShared = (provider: string) => refs.includes(provider) && (!shared.data || shared.data.some((p) => p.name === provider));
  const others = shared.data?.filter((p) => !refs.includes(p.name) && (!p.agent_types?.length || p.agent_types.includes(agent)));

  return (
    <>
      {stale && <StaleNotice onRetry={reloadList} />}
      <Section
        title={t('nav.providers')}
        count={data.length}
        actions={<Button variant="secondary" size="sm" onClick={() => setAdding(true)}>{t('providers.add')}</Button>}
      >
        {data.length === 0 ? <EmptyState title={t('providers.emptyProject')} hint={t('providers.emptyProjectHint')} /> : (
          <List>
            {data.map((p) => (
              <Row
                key={p.name}
                title={p.name}
                detail={[isShared(p.name) && t('providers.global'), p.model, p.base_url].filter(Boolean).join(' · ')}
                meta={p.active && <Status tone="ok">{t('providers.active')}</Status>}
                actions={!p.active && (
                  <>
                    <Button variant="secondary" size="sm" onClick={() => act(() => activateProvider(name, p.name))} aria-label={`${t('providers.activate')}: ${p.name}`}>
                      {t('providers.activate')}
                    </Button>
                    <Menu
                      label={t('cron.moreActions', { name: p.name })}
                      items={[{
                        label: t('providers.remove'),
                        danger: true,
                        onSelect: () => setRemoving(p.name),
                      }]}
                    />
                  </>
                )}
              />
            ))}
          </List>
        )}
      </Section>

      {adding && (
        <AddProvider
          others={others}
          shared={shared}
          onClose={() => setAdding(false)}
          onLink={(provider) => saveProviderRefs(name, [...refs, provider])}
          onCreate={(provider) => addProvider(name, provider)}
          onSaved={() => { setAdding(false); reloadAll(); }}
        />
      )}
      <ConfirmDialog
        open={removing !== ''}
        title={t('providers.removeTitle')}
        confirmLabel={t('providers.remove')}
        danger
        failedTitle={t('errors.delete')}
        // Also takes a shared one out of the project, in the config and in the running agent.
        onConfirm={async () => { await removeProvider(name, removing); reloadAll(); }}
        onClose={() => setRemoving('')}
      >
        {t(isShared(removing) ? 'providers.removeSharedBody' : 'providers.removeBody', { name: removing })}
      </ConfirmDialog>
    </>
  );
}

interface AddProviderProps {
  /** The shared providers that this project doesn't use yet, once they are loaded. */
  others?: GlobalProvider[];
  shared: ReturnType<typeof useLoad<GlobalProvider[]>>;
  onClose: () => void;
  onLink: (name: string) => Promise<unknown>;
  onCreate: (provider: Record<string, string>) => Promise<unknown>;
  onSaved: () => void;
}

function AddProvider({ others, shared, onClose, onLink, onCreate, onSaved }: AddProviderProps) {
  const { t } = useTranslation();
  const [mode, setMode] = useState<'shared' | 'own'>('shared');
  const [form, setForm] = useState({ name: '', api_key: '', base_url: '', model: '' });
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const change = (fields: Partial<typeof form>) => setForm((old) => ({ ...old, ...fields }));

  const save = async (action: () => Promise<unknown>) => {
    setSaving(true);
    setError(null);
    try {
      await action();
      onSaved();
    } catch (e) {
      setError(e);
      setSaving(false);
    }
  };
  const problem = error !== null && <ErrorNotice title={t('errors.save')} error={error} />;

  return (
    <Modal open onClose={onClose} busy={saving} title={t('providers.add')}>
      <form noValidate onSubmit={(e) => { e.preventDefault(); if (mode === 'own' && form.name.trim()) save(() => onCreate(form)); }} className="space-y-4">
        <Segmented
          label={t('providers.which')}
          value={mode}
          onChange={(next) => { setMode(next); setError(null); }}
          options={[{ value: 'shared', label: t('providers.linkGlobal') }, { value: 'own', label: t('providers.addCustom') }]}
        />
        {mode === 'shared' ? (
          <>
            {shared.stale && <StaleNotice onRetry={shared.reload} />}
            {!others ? (
              shared.error === undefined ? <Loading rows={2} /> : <LoadError error={shared.error} onRetry={shared.reload} />
            ) : others.length === 0 ? (
              <EmptyState title={t('providers.allLinked')} action={<More to="/settings/providers">{t('providers.manageGlobal')}</More>} />
            ) : (
              <List>
                {others.map((p) => (
                  <Row key={p.name} title={p.name} detail={[p.model, p.base_url].filter(Boolean).join(' · ')} disabled={saving} onClick={() => save(() => onLink(p.name))} />
                ))}
              </List>
            )}
            {problem}
          </>
        ) : (
          <>
            <Input label={t('providers.name')} value={form.name} onChange={(e) => change({ name: e.target.value })} autoComplete="off" />
            <SecretInput label={t('providers.apiKey')} value={form.api_key} onChange={(e) => change({ api_key: e.target.value })} />
            <Input label={t('providers.baseUrl')} value={form.base_url} onChange={(e) => change({ base_url: e.target.value })} placeholder="https://api.example.com" />
            <Input label={t('providers.model')} value={form.model} onChange={(e) => change({ model: e.target.value })} />
            {problem}
            <ModalFooter>
              <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
              <Button type="submit" loading={saving} disabled={!form.name.trim()}>{t('providers.add')}</Button>
            </ModalFooter>
          </>
        )}
      </form>
    </Modal>
  );
}
