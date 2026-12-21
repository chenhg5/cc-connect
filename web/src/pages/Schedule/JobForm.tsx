import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { ChatCircleIcon, TerminalWindowIcon } from '@phosphor-icons/react';
import { Button, ErrorNotice, Input, Modal, ModalFooter, Select, Switch, Textarea } from '@/components/ui';
import { createCronJob, updateCronJob, type CronJob } from '@/api/cron';
import { listSessions } from '@/api/sessions';
import { cn } from '@/lib/utils';
import { CRON_PRESETS, describeCron } from '@/lib/cronPresets';

const MODE_OPTIONS = ['bypassPermissions', 'acceptEdits', 'auto', 'plan', 'dontAsk'] as const;

/* ── Cron Schedule Picker (dropdown + custom input) ── */
const CUSTOM_VALUE = '__custom__';

function CronPicker({ label, value, onChange }: { label: string; value: string; onChange: (v: string) => void }) {
  const { t, i18n } = useTranslation();
  const isPreset = CRON_PRESETS.includes(value);
  const [custom, setCustom] = useState(!isPreset && !!value);

  const selectValue = custom ? CUSTOM_VALUE : value;

  const handleSelect = (v: string) => {
    if (v === CUSTOM_VALUE) {
      setCustom(true);
    } else {
      setCustom(false);
      onChange(v);
    }
  };

  return (
    <div className="space-y-2">
      <Select
        label={label}
        value={selectValue}
        onChange={handleSelect}
        placeholder={t('cron.selectSchedule')}
        options={[
          ...CRON_PRESETS.map(expr => ({ value: expr, label: `${describeCron(expr, t, i18n.language)} (${expr})` })),
          { value: CUSTOM_VALUE, label: t('cron.customExpression') },
        ]}
      />
      {custom && (
        <Input
          placeholder="0 9 * * 1-5"
          value={value}
          onChange={e => onChange(e.target.value)}
          className="font-mono text-xs"
        />
      )}
    </div>
  );
}

/* ── Job form type ── */
interface JobForm {
  project: string;
  session_key: string;
  cron_expr: string;
  prompt: string;
  exec: string;
  description: string;
  silent: boolean;
  enabled: boolean;
  mode: string;
  _type: 'prompt' | 'exec';
}

const emptyForm: JobForm = {
  project: '', session_key: '', cron_expr: '', prompt: '', exec: '',
  description: '', silent: false, enabled: true, mode: '', _type: 'prompt',
};

const formFor = (job: CronJob): JobForm => ({
  project: job.project,
  session_key: job.session_key,
  cron_expr: job.cron_expr,
  prompt: job.prompt,
  exec: job.exec,
  description: job.description,
  silent: !!job.silent,
  enabled: job.enabled,
  mode: job.mode || '',
  _type: job.exec ? 'exec' : 'prompt',
});

interface Props {
  /** The job to change, or null for a new one. */
  job: CronJob | null;
  projects: string[];
  onClose: () => void;
  onSaved: () => void;
}

export default function JobForm({ job, projects, onClose, onSaved }: Props) {
  const { t } = useTranslation();
  const [form, setForm] = useState<JobForm>(() => (job ? formFor(job) : emptyForm));
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [sessionKeys, setSessionKeys] = useState<string[]>([]);

  useEffect(() => {
    if (!form.project) { setSessionKeys([]); return; }
    let cancelled = false;
    listSessions(form.project).then(data => {
      if (cancelled) return;
      const keys = new Set<string>();
      for (const s of data.sessions || []) {
        if (s.session_key) keys.add(s.session_key);
      }
      setSessionKeys([...keys]);
    }).catch(() => { if (!cancelled) setSessionKeys([]); });
    return () => { cancelled = true; };
  }, [form.project]);

  const handleSave = async () => {
    setSaving(true);
    setSaveError(null);
    const activePrompt = form._type === 'prompt' ? form.prompt : '';
    const activeExec   = form._type === 'exec'   ? form.exec   : '';
    try {
      if (job) {
        const updates: Record<string, any> = {};
        if (form.cron_expr !== job.cron_expr) updates.cron_expr = form.cron_expr;
        if (form.description !== job.description) updates.description = form.description;
        if (activePrompt !== job.prompt) updates.prompt = activePrompt;
        if (activeExec !== job.exec) updates.exec = activeExec;
        if (form.project !== job.project) updates.project = form.project;
        if (form.session_key !== job.session_key) updates.session_key = form.session_key;
        if (form.silent !== !!job.silent) updates.silent = form.silent;
        if (form.enabled !== job.enabled) updates.enabled = form.enabled;
        if ((form.mode || '') !== (job.mode || '')) updates.mode = form.mode;
        if (Object.keys(updates).length > 0) {
          await updateCronJob(job.id, updates);
        }
      } else {
        const body: any = { ...form, prompt: activePrompt, exec: activeExec };
        delete body._type;
        if (!body.prompt) delete body.prompt;
        if (!body.exec) delete body.exec;
        await createCronJob(body);
      }
      onSaved();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal open onClose={onClose} title={job ? t('cron.editJob') : t('cron.add')} busy={saving}>
      <form noValidate onSubmit={e => { e.preventDefault(); handleSave(); }} className="space-y-4">
        <Select
          label={t('cron.project')}
          value={form.project}
          onChange={v => setForm({ ...form, project: v })}
          options={projects.map(p => ({ value: p, label: p }))}
          placeholder={t('cron.selectProject')}
        />

        <CronPicker label={t('cron.schedule')} value={form.cron_expr} onChange={v => setForm({ ...form, cron_expr: v })} />

        <Input
          label={t('cron.description')}
          value={form.description}
          onChange={e => setForm({ ...form, description: e.target.value })}
          placeholder={t('cron.descPlaceholder')}
        />

        {/* Task type: prompt or exec, mutually exclusive */}
        <div>
          <label className="block text-sm font-medium text-gray-700 dark:text-gray-300 mb-1.5">
            {t('cron.taskType')}
          </label>
          <div className="flex gap-2">
            <button
              type="button"
              onClick={() => setForm({ ...form, _type: 'prompt' as const })}
              className={cn(
                'flex-1 flex items-center justify-center gap-1.5 py-2 rounded-lg text-sm font-medium transition-all',
                form._type === 'prompt'
                  ? 'bg-accent/15 text-accent ring-1 ring-accent/30'
                  : 'bg-gray-50 dark:bg-white/[0.04] text-gray-500 dark:text-gray-400 hover:bg-gray-100 dark:hover:bg-white/[0.08]',
              )}
            >
              <ChatCircleIcon size={16} /> {t('cron.prompt')}
            </button>
            <button
              type="button"
              onClick={() => setForm({ ...form, _type: 'exec' as const })}
              className={cn(
                'flex-1 flex items-center justify-center gap-1.5 py-2 rounded-lg text-sm font-medium transition-all',
                form._type === 'exec'
                  ? 'bg-amber-500/15 text-amber-600 dark:text-amber-400 ring-1 ring-amber-500/30'
                  : 'bg-gray-50 dark:bg-white/[0.04] text-gray-500 dark:text-gray-400 hover:bg-gray-100 dark:hover:bg-white/[0.08]',
              )}
            >
              <TerminalWindowIcon size={16} /> {t('cron.exec')}
            </button>
          </div>
        </div>

        {form._type === 'prompt' ? (
          <Textarea
            label={t('cron.prompt')}
            value={form.prompt}
            onChange={e => setForm({ ...form, prompt: e.target.value })}
            rows={3}
            placeholder={t('cron.promptPlaceholder')}
          />
        ) : (
          <Input
            label={t('cron.exec')}
            value={form.exec}
            onChange={e => setForm({ ...form, exec: e.target.value })}
            placeholder="npm run report"
          />
        )}

        <Select
          label={t('cron.sessionKey')}
          value={form.session_key}
          onChange={v => setForm({ ...form, session_key: v })}
          options={[{ value: '', label: t('cron.selectSessionKey') }, ...sessionKeys.map(k => ({ value: k, label: k }))]}
        />

        <Select
          label={t('cron.mode')}
          value={form.mode}
          onChange={v => setForm({ ...form, mode: v })}
          options={[{ value: '', label: t('cron.modeDefault') }, ...MODE_OPTIONS.map(m => ({ value: m, label: m }))]}
        />

        <div className="flex items-center gap-6 pt-1">
          <label className="flex items-center gap-2 text-sm text-ink">
            <Switch checked={form.enabled} onChange={v => setForm({ ...form, enabled: v })} />
            {t('cron.enabled')}
          </label>
          <label className="flex items-center gap-2 text-sm text-ink">
            <Switch checked={form.silent} onChange={v => setForm({ ...form, silent: v })} />
            {t('cron.silent')}
          </label>
        </div>

        {saveError !== null && <ErrorNotice title={t('errors.save')} error={saveError} />}

        <ModalFooter>
          <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
          <Button type="submit" loading={saving}>
            {job ? t('common.save') : t('cron.add')}
          </Button>
        </ModalFooter>
      </form>
    </Modal>
  );
}
