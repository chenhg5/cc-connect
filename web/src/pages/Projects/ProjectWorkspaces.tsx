import { useCallback, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button, EmptyState, ErrorNotice, Fields, Input, List, LoadError, Loading, Menu, Modal, ModalFooter, Row, SaveBar, Section, StaleNotice, Status, SwitchField, boxClass,
} from '@/components/ui';
import type { useDraft } from '@/hooks/useDraft';
import { useLoad } from '@/hooks/useLoad';
import { bindWorkspace, listWorkspaces, unbindWorkspace, updateProject, type ProjectDetail } from '@/api/projects';
import { attempt, toast } from '@/store/toast';
import { cn } from '@/lib/utils';
import type { Restart } from './ProjectDetail';

export const workspacesOf = (project: ProjectDetail) => ({
  workspace_mode: project.workspace_mode || '',
  workspace_base_dir: project.workspace_base_dir || '',
});

const MULTI = 'multi-workspace';

interface Props {
  project: ProjectDetail;
  draft: ReturnType<typeof useDraft<ReturnType<typeof workspacesOf>>>;
  reload: () => Promise<boolean>;
  onRestart: (reason: Restart) => void;
}

/** Whether each chat has a folder of its own, and which chat has which. */
export default function ProjectWorkspaces({ project, draft, reload, onRestart }: Props) {
  const { t } = useTranslation();
  const { values, set, changed, discard, settle } = draft;
  const [saving, setSaving] = useState(false);
  const [missing, setMissing] = useState(false);
  const on = values.workspace_mode === MULTI;

  const save = async () => {
    if (on && !values.workspace_base_dir.trim()) {
      setMissing(true);
      return;
    }
    setSaving(true);
    let restart = false;
    const saved = await attempt(async () => {
      const answer = await updateProject(project.name, values) as { restart_required?: boolean } | undefined;
      restart = !!answer?.restart_required;
    }, t('errors.save'));
    if (saved) {
      // Without the new values the form would fall back to the old ones, and the next save would write them.
      if (await reload()) settle(values);
      if (restart) onRestart('settings');
      else toast(t('common.saved'));
    }
    setSaving(false);
  };

  return (
    <>
      <Section title={t('projects.workspaceMode')} hint={t('projects.workspaceModeHint')}>
        <Fields>
          <SwitchField
            label={t('projects.workspaceModeEnable')}
            hint={t('projects.workspaceModeWarning')}
            checked={on}
            onChange={(next) => set({ workspace_mode: next ? MULTI : '' })}
          />
          <Input
            label={t('projects.workspaceBaseDir')}
            value={values.workspace_base_dir}
            onChange={(e) => { set({ workspace_base_dir: e.target.value }); setMissing(false); }}
            error={missing && on && t('projects.workspaceBaseDirRequired')}
            placeholder="/path/to/workspaces"
            disabled={!on}
          />
        </Fields>
      </Section>
      {project.workspace_mode === MULTI && <Bindings project={project} />}
      <SaveBar changed={changed} saving={saving} onSave={save} onDiscard={discard} />
    </>
  );
}

function Bindings({ project }: { project: ProjectDetail }) {
  const { t } = useTranslation();
  const { name } = project;
  const load = useCallback((signal: AbortSignal) => listWorkspaces(name, signal), [name]);
  const { data, error, stale, reload } = useLoad(load);
  const [adding, setAdding] = useState(false);
  const bindings = data?.bindings || [];

  return (
    <Section
      title={t('projects.workspaceBindings')}
      count={bindings.length}
      actions={<Button variant="secondary" size="sm" onClick={() => setAdding(true)}>{t('projects.workspaceAddBinding')}</Button>}
    >
      {stale && <StaleNotice className="mb-3" onRetry={reload} />}
      {!data ? (
        error === undefined ? <Loading rows={3} /> : <LoadError error={error} onRetry={reload} />
      ) : bindings.length === 0 ? (
        <EmptyState title={t('projects.workspaceNoBindings')} />
      ) : (
        <List>
          {bindings.map((b) => (
            <Row
              key={b.channel_key}
              title={b.channel_name || b.channel_key}
              detail={b.workspace}
              meta={<Status tone={b.active ? 'ok' : 'off'}>{t(b.active ? 'projects.workspaceActive' : 'projects.workspaceIdle')}</Status>}
              actions={(
                <Menu
                  label={t('cron.moreActions', { name: b.channel_name || b.channel_key })}
                  items={[{
                    label: t('providers.remove'),
                    danger: true,
                    onSelect: async () => { if (await attempt(() => unbindWorkspace(name, b.channel_key), t('errors.delete'))) await reload(); },
                  }]}
                />
              )}
            />
          ))}
        </List>
      )}
      {adding && (
        <BindDialog
          baseDir={project.workspace_base_dir}
          suggestions={data?.suggestions || []}
          onClose={() => setAdding(false)}
          onSave={async (binding) => { await bindWorkspace(name, binding); setAdding(false); reload(); }}
        />
      )}
    </Section>
  );
}

interface BindDialogProps {
  baseDir?: string;
  /** Folders that no chat uses yet. */
  suggestions: string[];
  onClose: () => void;
  onSave: (binding: { channel_key: string; channel_name?: string; workspace: string }) => Promise<void>;
}

function BindDialog({ baseDir, suggestions, onClose, onSave }: BindDialogProps) {
  const { t } = useTranslation();
  const [key, setKey] = useState('');
  const [channel, setChannel] = useState('');
  const [path, setPath] = useState('');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const ready = key.trim() !== '' && path.trim() !== '';

  const save = async () => {
    if (!ready) return;
    setSaving(true);
    setError(null);
    try {
      await onSave({ channel_key: key.trim(), channel_name: channel.trim() || undefined, workspace: path.trim() });
    } catch (e) {
      setError(e);
      setSaving(false);
    }
  };

  return (
    <Modal open onClose={onClose} busy={saving} title={t('projects.workspaceAddBinding')}>
      <form noValidate onSubmit={(e) => { e.preventDefault(); save(); }} className="space-y-4">
        <Input label={t('projects.workspaceChannelKey')} value={key} onChange={(e) => setKey(e.target.value)} placeholder="slack:C0123456" autoComplete="off" />
        <Input label={t('projects.workspaceChannelName')} value={channel} onChange={(e) => setChannel(e.target.value)} placeholder="#general" autoComplete="off" />
        <Input label={t('projects.workspacePath')} value={path} onChange={(e) => setPath(e.target.value)} placeholder={`${baseDir || '/path/to/workspaces'}/...`} autoComplete="off" spellCheck={false} />
        {suggestions.length > 0 && (
          <div>
            <p className="mb-1.5 text-ui text-ink-2">{t('projects.workspaceSuggestions')}</p>
            <ul className={cn(boxClass, 'max-h-44 divide-y divide-line overflow-y-auto')}>
              {suggestions.map((folder) => <Row key={folder} dense title={folder} onClick={() => setPath(folder)} />)}
            </ul>
          </div>
        )}
        {error !== null && <ErrorNotice title={t('errors.save')} error={error} />}
        <ModalFooter>
          <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
          <Button type="submit" loading={saving} disabled={!ready}>{t('projects.workspaceBind')}</Button>
        </ModalFooter>
      </form>
    </Modal>
  );
}
