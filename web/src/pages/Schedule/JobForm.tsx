import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { CaretRightIcon } from '@phosphor-icons/react';
import { Button, ErrorNotice, Input, Modal, ModalFooter, Segmented, Select, SwitchField, Textarea } from '@/components/ui';
import { labelClass } from '@/components/ui/Fields';
import { createCronJob, updateCronJob, type CronJob } from '@/api/cron';
import { listSessions, type Session } from '@/api/sessions';
import { appName } from '@/lib/names';
import { buildCron, parseSchedule, type Schedule } from '@/lib/schedule';
import { cn } from '@/lib/utils';
import { sessionOwnerLabel } from '@/pages/Sessions/sessionIdentity';
import SchedulePicker from './SchedulePicker';

const MODE_OPTIONS = ['bypassPermissions', 'acceptEdits', 'auto', 'plan', 'dontAsk'] as const;

interface Form {
  description: string;
  type: 'prompt' | 'exec';
  prompt: string;
  exec: string;
  schedule: Schedule;
  project: string;
  session_key: string;
  mode: string;
  silent: boolean;
}

type Field = 'task' | 'schedule' | 'project' | 'chat';

const formFor = (job: CronJob | null, projects: string[]): Form => ({
  description: job?.description || '',
  type: job?.exec ? 'exec' : 'prompt',
  prompt: job?.prompt || '',
  exec: job?.exec || '',
  schedule: parseSchedule(job ? job.cron_expr : '0 9 * * *'),
  project: job?.project || (projects.length === 1 ? projects[0] : ''),
  session_key: job?.session_key || '',
  mode: job?.mode || '',
  silent: !!job?.silent,
});

/** What the API stores for this form. */
function fieldsOf(form: Form, job: CronJob | null) {
  // An expression that nobody changed stays the way it was written.
  const untouched = job && buildCron(form.schedule) === buildCron(parseSchedule(job.cron_expr));
  return {
    description: form.description.trim(),
    prompt: form.type === 'prompt' ? form.prompt : '',
    exec: form.type === 'exec' ? form.exec : '',
    cron_expr: untouched ? job.cron_expr : buildCron(form.schedule),
    project: form.project,
    session_key: form.session_key,
    mode: form.mode,
    silent: form.silent,
  };
}

interface Chat {
  key: string;
  label: string;
}

/** The chats a result can go to. Several sessions can belong to one chat; the newest one names it. */
function chatsOf(sessions: Session[], t: (key: string, vars: Record<string, string>) => string): Chat[] {
  const byKey = new Map<string, Session>();
  const changed = (s: Session) => s.updated_at || s.created_at || '';
  for (const session of [...sessions].sort((a, b) => changed(b).localeCompare(changed(a)))) {
    if (session.session_key && !byKey.has(session.session_key)) byKey.set(session.session_key, session);
  }
  const chats = [...byKey].map(([key, session]) => {
    const app = appName(session.platform || key.split(':')[0]);
    const owner = sessionOwnerLabel(session);
    return { key, label: owner ? t('cron.chatOnApp', { chat: owner, app }) : key };
  });
  // Two chats with the same name can only be told apart by their key.
  return chats.map((chat) => (chats.some((c) => c !== chat && c.label === chat.label) ? { ...chat, label: `${chat.label} (${chat.key})` } : chat));
}

interface Props {
  /** The job to change, or null for a new one. */
  job: CronJob | null;
  projects: string[];
  onClose: () => void;
  onSaved: () => void;
}

export default function JobForm({ job, projects, onClose, onSaved }: Props) {
  const { t } = useTranslation();
  const formRef = useRef<HTMLFormElement>(null);
  const [form, setForm] = useState(() => formFor(job, projects));
  const [errors, setErrors] = useState<Partial<Record<Field, string>>>({});
  // Open from the start when something in there is set.
  const [showMore] = useState(!!job?.mode || !!job?.silent);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<unknown>(null);
  // The chats of the chosen project; undefined until they are known.
  const [chats, setChats] = useState<Chat[]>();
  const [chatsFailed, setChatsFailed] = useState(false);

  const change = (fields: Partial<Form>, field?: Field) => {
    setForm((old) => ({ ...old, ...fields }));
    if (field) setErrors((old) => ({ ...old, [field]: undefined }));
  };

  useEffect(() => {
    setChats(undefined);
    setChatsFailed(false);
    if (!form.project) return;
    const loading = new AbortController();
    listSessions(form.project, loading.signal).then(({ sessions }) => {
      if (loading.signal.aborted) return;
      const found = chatsOf(sessions || [], t);
      setChats(found);
      // Nothing to choose from.
      if (found.length === 1) setForm((old) => ({ ...old, session_key: old.session_key || found[0].key }));
    }, () => { if (!loading.signal.aborted) setChatsFailed(true); });
    return () => loading.abort();
  }, [form.project, t]);

  const check = () => {
    const found: Partial<Record<Field, string>> = {};
    if (!form[form.type].trim()) found.task = t(form.type === 'prompt' ? 'cron.promptMissing' : 'cron.commandMissing');
    if (!buildCron(form.schedule)) found.schedule = t('cron.expressionMissing');
    if (!form.project) found.project = t('cron.projectMissing');
    else if (!form.session_key) found.chat = t('cron.chatMissing');
    return found;
  };

  const save = async () => {
    const found = check();
    setErrors(found);
    if (Object.keys(found).length > 0) {
      requestAnimationFrame(() => formRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus());
      return;
    }
    setSaving(true);
    setSaveError(null);
    const fields = fieldsOf(form, job);
    try {
      if (job) {
        const before: Record<string, unknown> = fieldsOf(formFor(job, projects), job);
        const updates = Object.fromEntries(Object.entries(fields).filter(([key, value]) => value !== before[key]));
        if (Object.keys(updates).length > 0) await updateCronJob(job.id, updates);
      } else {
        await createCronJob(fields);
      }
      onSaved();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  const noChats = chats?.length === 0 && !form.session_key;

  return (
    <Modal open onClose={onClose} title={job ? t('cron.editJob') : t('cron.add')} busy={saving}>
      <form ref={formRef} noValidate onSubmit={(e) => { e.preventDefault(); save(); }} className="space-y-5">
        <Input
          label={t('cron.name')}
          value={form.description}
          onChange={(e) => change({ description: e.target.value })}
          placeholder={t('cron.namePlaceholder')}
          autoComplete="off"
        />

        <div className="space-y-2">
          <Segmented
            label={t('cron.what')}
            value={form.type}
            onChange={(type) => change({ type }, 'task')}
            options={[{ value: 'prompt', label: t('cron.askAgent') }, { value: 'exec', label: t('cron.runCommand') }]}
          />
          {form.type === 'prompt' ? (
            <Textarea
              aria-label={t('cron.prompt')}
              value={form.prompt}
              onChange={(e) => change({ prompt: e.target.value }, 'task')}
              rows={3}
              placeholder={t('cron.promptPlaceholder')}
              error={errors.task}
            />
          ) : (
            <Input
              aria-label={t('cron.command')}
              value={form.exec}
              onChange={(e) => change({ exec: e.target.value }, 'task')}
              placeholder="npm run report"
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              className="font-mono"
              error={errors.task}
            />
          )}
        </div>

        <SchedulePicker value={form.schedule} onChange={(schedule) => change({ schedule }, 'schedule')} error={errors.schedule} />

        <fieldset>
          <legend className={cn(labelClass, 'mb-1.5')}>{t('cron.where')}</legend>
          <div className="grid gap-2 sm:grid-cols-2">
            <Select
              aria-label={t('cron.project')}
              value={form.project}
              onChange={(project) => { change({ project, session_key: '' }, 'project'); setErrors((old) => ({ ...old, chat: undefined })); }}
              options={projects.map((p) => ({ value: p, label: p }))}
              placeholder={t('cron.selectProject')}
              error={errors.project}
            />
            <Select
              aria-label={t('cron.chat')}
              value={form.session_key}
              onChange={(session_key) => change({ session_key }, 'chat')}
              options={(chats ?? []).map(({ key, label }) => ({ value: key, label }))}
              placeholder={t(noChats ? 'cron.noChats' : 'cron.selectChat')}
              disabled={!form.project || noChats}
              error={errors.chat}
            />
          </div>
          {noChats && <p className="mt-1.5 text-sm text-ink-2 md:text-ui">{t('cron.noChatsHint')}</p>}
          {chatsFailed && <p role="alert" className="mt-1.5 text-sm text-ink-2 md:text-ui">{t('home.chatsUnknown', { project: form.project })}</p>}
        </fieldset>

        <details
          className="group/more scroll-mb-24 md:scroll-mb-[72px]"
          open={showMore}
          onToggle={(e) => { if (e.currentTarget.open && !showMore) e.currentTarget.scrollIntoView({ block: 'nearest', behavior: 'smooth' }); }}
        >
          <summary className="-ml-1 inline-flex h-11 cursor-pointer list-none items-center gap-1 rounded pr-1 text-ui text-ink-2 hover:text-ink md:h-7 [&::-webkit-details-marker]:hidden">
            <CaretRightIcon size={16} className="transition-transform duration-150 group-open/more:rotate-90" />
            {t('cron.moreOptions')}
          </summary>
          <div className="space-y-4 pt-3">
            {form.type === 'prompt' && (
              <Select
                label={t('cron.mode')}
                value={form.mode}
                onChange={(mode) => change({ mode })}
                options={[{ value: '', label: t('cron.modeDefault') }, ...MODE_OPTIONS.map((m) => ({ value: m, label: m }))]}
              />
            )}
            <SwitchField
              label={t('cron.skipStart')}
              hint={t('cron.skipStartHint')}
              checked={form.silent}
              onChange={(silent) => change({ silent })}
            />
          </div>
        </details>

        {saveError !== null && <ErrorNotice title={t('errors.save')} error={saveError} />}

        <ModalFooter>
          <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
          <Button type="submit" loading={saving}>{job ? t('common.save') : t('cron.add')}</Button>
        </ModalFooter>
      </form>
    </Modal>
  );
}
