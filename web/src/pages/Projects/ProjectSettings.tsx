import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useNavigate } from 'react-router-dom';
import { Button, ConfirmDialog, FieldRow, Fields, Input, SaveBar, Section, Select, SwitchField } from '@/components/ui';
import type { useDraft } from '@/hooks/useDraft';
import { useLoad } from '@/hooks/useLoad';
import { deleteProject, listAgentTypes, updateProject, type ProjectDetail } from '@/api/projects';
import { SERVER_LANGUAGES } from '@/lib/languages';
import { agentName, appName } from '@/lib/names';
import { attempt, toast } from '@/store/toast';
import type { Restart } from './ProjectDetail';

// The values must match what each agent's `normalizeMode` / `PermissionModes` knows:
//   claudecode: agent/claudecode/claudecode.go (PermissionModes)
//   codex:      agent/codex/codex.go           (normalizeMode)
//   droid:      agent/droid/droid.go           (PermissionModes)
const CLAUDECODE_MODES = [
  { value: 'default', label: 'default' },
  { value: 'acceptEdits', label: 'acceptEdits (edit)' },
  { value: 'plan', label: 'plan' },
  { value: 'bypassPermissions', label: 'bypassPermissions (yolo)' },
  { value: 'dontAsk', label: 'dontAsk' },
];
const CODEX_MODES = [
  { value: 'suggest', label: 'suggest (default)' },
  { value: 'auto-edit', label: 'auto-edit' },
  { value: 'full-auto', label: 'full-auto' },
  { value: 'yolo', label: 'yolo (bypass)' },
];
const DROID_MODES = [
  { value: 'default', label: 'default' },
  { value: 'low', label: 'low' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: 'yolo', label: 'yolo (bypass)' },
];
// Other agents get the modes of Claude Code.
const modesOf = (agent: string) => (agent === 'codex' ? CODEX_MODES : agent === 'droid' ? DROID_MODES : CLAUDECODE_MODES);

/** The form's values. A setting that isn't in the config has the server's default. */
export const settingsOf = (project: ProjectDetail) => ({
  agent_type: project.agent_type || '',
  work_dir: project.work_dir || '',
  mode: project.agent_mode || 'default',
  reply_footer: project.reply_footer !== false,
  show_context_indicator: project.show_context_indicator !== false,
  show_workdir_indicator: project.show_workdir_indicator !== false,
  inject_sender: project.inject_sender === true,
  language: project.settings?.language || '',
  admin_from: project.settings?.admin_from || '',
  disabled_commands: project.settings?.disabled_commands?.join(', ') || '',
  platform_allow_from: Object.fromEntries(
    (project.platform_configs || []).flatMap(({ type, allow_from: from }) => (from === undefined ? [] : [[type, from]])),
  ) as Record<string, string>,
});

type Settings = ReturnType<typeof settingsOf>;

interface Props {
  project: ProjectDetail;
  draft: ReturnType<typeof useDraft<Settings>>;
  reload: () => Promise<boolean>;
  onRestart: (reason: Restart) => void;
}

export default function ProjectSettings({ project, draft, reload, onRestart }: Props) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const { values, set, changed, discard, settle } = draft;
  const { data } = useLoad(loadAgents);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const newAgent = values.agent_type !== project.agent_type;

  const save = async () => {
    const { agent_type: agentType, disabled_commands: commands, ...others } = values;
    setSaving(true);
    let restart = false;
    const saved = await attempt(async () => {
      const answer = await updateProject(project.name, {
        ...others,
        disabled_commands: commands.split(',').map((s) => s.trim()).filter(Boolean),
        ...(newAgent ? { agent_type: agentType } : {}),
      }) as { restart_required?: boolean } | undefined;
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

  const text = (key: 'work_dir' | 'admin_from' | 'disabled_commands', label: string, hint: string | undefined, placeholder: string) => (
    <Input label={label} hint={hint} value={values[key]} onChange={(e) => set({ [key]: e.target.value })} placeholder={placeholder} autoComplete="off" spellCheck={false} />
  );
  const toggle = (key: 'reply_footer' | 'show_context_indicator' | 'show_workdir_indicator' | 'inject_sender', name: string) => (
    <SwitchField label={t(`projects.${name}`)} hint={t(`projects.${name}Hint`)} checked={values[key]} onChange={(on) => set({ [key]: on })} />
  );

  return (
    <>
      <Section title={t('projects.agentSettings')}>
        <Fields>
          <Select
            label={t('projects.agentType')}
            value={values.agent_type}
            onChange={(agent_type) => set({ agent_type })}
            options={(data ?? [project.agent_type]).map((agent) => ({ value: agent, label: agentName(agent) }))}
            hint={newAgent && t('projects.agentTypeChangeHint')}
          />
          {text('work_dir', t('projects.workDir'), undefined, '/path/to/project')}
          <Select label={t('projects.agentMode')} value={values.mode} onChange={(mode) => set({ mode })} options={modesOf(values.agent_type)} />
        </Fields>
      </Section>

      <Section title={t('projects.replies')}>
        <Fields>
          <Select
            label={t('projects.language')}
            value={values.language}
            onChange={(language) => set({ language })}
            options={[{ value: '', label: t('projects.languageDefault') }, ...SERVER_LANGUAGES]}
          />
          {toggle('reply_footer', 'replyFooter')}
          {toggle('show_context_indicator', 'showCtxIndicator')}
          {toggle('show_workdir_indicator', 'showWorkdirIndicator')}
          {toggle('inject_sender', 'injectSender')}
        </Fields>
      </Section>

      <Section title={t('projects.platformAccess')}>
        <Fields>
          {text('admin_from', t('projects.adminFrom'), t('projects.adminFromHint'), 'user1, user2')}
          {(project.platform_configs || []).map(({ type }) => (
            <Input
              key={type}
              label={t('projects.allowedOn', { app: appName(type) })}
              hint={t('projects.allowedHint')}
              value={values.platform_allow_from[type] ?? ''}
              onChange={(e) => set({ platform_allow_from: { ...values.platform_allow_from, [type]: e.target.value } })}
              placeholder="user1, user2"
              autoComplete="off"
              spellCheck={false}
            />
          ))}
          {text('disabled_commands', t('projects.disabledCommands'), t('projects.disabledCommandsHint'), 'restart, upgrade, cron')}
        </Fields>
      </Section>

      <Section title={t('projects.dangerZone')}>
        <Fields>
          <FieldRow label={t('projects.deleteTitle')} hint={t('projects.deleteHint')}>
            <Button variant="danger" size="sm" onClick={() => setDeleting(true)}>{t('common.delete')}</Button>
          </FieldRow>
        </Fields>
      </Section>

      <SaveBar changed={changed} saving={saving} onSave={save} onDiscard={discard} />
      <ConfirmDialog
        open={deleting}
        title={t('projects.deleteTitle')}
        confirmLabel={t('common.delete')}
        danger
        failedTitle={t('errors.delete')}
        onConfirm={async () => {
          const answer = await deleteProject(project.name);
          // Both at once, so that the second dialog never opens on top of the first.
          setDeleting(false);
          if (answer.restart_required) onRestart('deleted');
          else navigate('/projects');
        }}
        onClose={() => setDeleting(false)}
      >
        {t('projects.deleteConfirm', { name: project.name })}
      </ConfirmDialog>
    </>
  );
}

const loadAgents = async () => ((await listAgentTypes()).agents || []).sort();
