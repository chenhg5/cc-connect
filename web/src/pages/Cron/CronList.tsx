import { useEffect, useState, useCallback, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ChatCircleIcon,
  ClockIcon,
  PlayIcon,
  PlusIcon,
  PowerIcon,
  TerminalWindowIcon,
  TrashIcon,
} from '@phosphor-icons/react';
import { Button, Badge, ConfirmDialog, Modal, ModalFooter, Input, Textarea, EmptyState, ErrorNotice, LoadError, Loading, Switch, Select } from '@/components/ui';
import { listCronJobs, createCronJob, updateCronJob, deleteCronJob, triggerCronJob, type CronJob } from '@/api/cron';
import { listProjects, type ProjectSummary } from '@/api/projects';
import { listSessions, type Session } from '@/api/sessions';
import { formatTime, cn } from '@/lib/utils';
import { attempt, toast } from '@/store/toast';
import { CRON_PRESETS, describeCron } from '@/lib/cronPresets';

const MODE_OPTIONS = ['bypassPermissions', 'acceptEdits', 'auto', 'plan', 'dontAsk'] as const;

/* ── Cron Schedule Picker (dropdown + custom input) ── */
const CUSTOM_VALUE = '__custom__';

function CronPicker({ label, value, onChange }: { label: string; value: string; onChange: (v: string) => void }) {
  const { t } = useTranslation();
  const isPreset = CRON_PRESETS.some(p => p.expr === value);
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
          ...CRON_PRESETS.map(p => ({ value: p.expr, label: `${t(p.key, p.vars)} (${p.expr})` })),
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

const jobName = (job: CronJob) => job.description || job.id;

/* ── Main page ── */
export default function CronList() {
  const { t } = useTranslation();
  const [jobs, setJobs] = useState<CronJob[]>([]);
  const [projects, setProjects] = useState<ProjectSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<unknown>(null);

  const [editJob, setEditJob] = useState<CronJob | null>(null);
  const [showForm, setShowForm] = useState(false);
  const [form, setForm] = useState<JobForm>({ ...emptyForm });
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [deleteJob, setDeleteJob] = useState<CronJob | null>(null);
  const [triggeringId, setTriggeringId] = useState<string | null>(null);
  const [sessionKeys, setSessionKeys] = useState<string[]>([]);

  const isEdit = !!editJob;

  const projectOptions = useMemo(
    () => projects.map(p => ({ value: p.name, label: p.name })),
    [projects],
  );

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

  const fetchData = useCallback(async () => {
    setLoading(true);
    try {
      const [cronData, projData] = await Promise.all([listCronJobs(), listProjects()]);
      setJobs(cronData.jobs || []);
      setProjects(projData.projects || []);
      setLoadError(null);
    } catch (e) {
      setLoadError(e);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetchData();
    const handler = () => fetchData();
    window.addEventListener('cc:refresh', handler);
    return () => window.removeEventListener('cc:refresh', handler);
  }, [fetchData]);

  const openAdd = () => {
    setEditJob(null);
    setSaveError(null);
    setForm({ ...emptyForm });
    setShowForm(true);
  };

  const openEdit = (job: CronJob) => {
    setEditJob(job);
    setSaveError(null);
    setForm({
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
    setShowForm(true);
  };

  const handleSave = async () => {
    setSaving(true);
    setSaveError(null);
    const activePrompt = form._type === 'prompt' ? form.prompt : '';
    const activeExec   = form._type === 'exec'   ? form.exec   : '';
    try {
      if (isEdit && editJob) {
        const updates: Record<string, any> = {};
        if (form.cron_expr !== editJob.cron_expr) updates.cron_expr = form.cron_expr;
        if (form.description !== editJob.description) updates.description = form.description;
        if (activePrompt !== editJob.prompt) updates.prompt = activePrompt;
        if (activeExec !== editJob.exec) updates.exec = activeExec;
        if (form.project !== editJob.project) updates.project = form.project;
        if (form.session_key !== editJob.session_key) updates.session_key = form.session_key;
        if (form.silent !== !!editJob.silent) updates.silent = form.silent;
        if (form.enabled !== editJob.enabled) updates.enabled = form.enabled;
        if ((form.mode || '') !== (editJob.mode || '')) updates.mode = form.mode;
        if (Object.keys(updates).length > 0) {
          await updateCronJob(editJob.id, updates);
        }
      } else {
        const body: any = { ...form, prompt: activePrompt, exec: activeExec };
        delete body._type;
        if (!body.prompt) delete body.prompt;
        if (!body.exec) delete body.exec;
        await createCronJob(body);
      }
      setShowForm(false);
      fetchData();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  const handleToggleEnabled = async (job: CronJob) => {
    if (await attempt(() => updateCronJob(job.id, { enabled: !job.enabled }), t('errors.action'))) fetchData();
  };

  const handleTrigger = async (job: CronJob) => {
    setTriggeringId(job.id);
    if (await attempt(() => triggerCronJob(job.id), t('errors.action'))) {
      toast(t('cron.triggerPending'));
      fetchData();
    }
    setTriggeringId(null);
  };

  if (loading && jobs.length === 0) {
    return <Loading />;
  }

  return (
    <div className="space-y-4 animate-fade-in ">
      <div className="flex justify-between items-center">
        <h2 className="text-lg font-semibold text-gray-900 dark:text-white">{t('cron.title')}</h2>
        <Button onClick={openAdd}><PlusIcon size={16} /> {t('cron.add')}</Button>
      </div>

      {loadError ? (
        <LoadError error={loadError} onRetry={fetchData} />
      ) : jobs.length === 0 ? (
        <EmptyState message={t('cron.noJobs')} icon={ClockIcon} />
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {jobs.map(job => (
            <div
              key={job.id}
              onClick={() => openEdit(job)}
              className={cn(
                'relative p-4 rounded-xl border transition-all cursor-pointer group',
                'bg-white dark:bg-white/[0.02]',
                job.enabled
                  ? 'border-gray-200/80 dark:border-white/[0.06] hover:border-accent/40 hover:shadow-md hover:shadow-accent/5'
                  : 'border-dashed border-gray-300/60 dark:border-white/[0.04] opacity-60 hover:opacity-80',
              )}
            >
              {/* Header */}
              <div className="flex items-center gap-2 mb-2">
                {job.prompt ? (
                  <ChatCircleIcon size={16} className="text-blue-400 shrink-0" />
                ) : (
                  <TerminalWindowIcon size={16} className="text-amber-400 shrink-0" />
                )}
                <span className="font-medium text-sm text-gray-900 dark:text-white truncate">
                  {jobName(job)}
                </span>
              </div>

              {/* Schedule badge + mode badge */}
              <div className="flex items-center gap-2 mb-3">
                <span className="inline-flex items-center gap-1 text-xs font-mono bg-accent/10 text-accent px-2 py-0.5 rounded-md">
                  <ClockIcon size={16} />
                  {describeCron(job.cron_expr, t)}
                </span>
                {job.silent && <Badge variant="default" className="text-xs px-1.5 py-0">silent</Badge>}
                <Badge variant="default" className="text-xs px-1.5 py-0">{job.mode || t('cron.modeDefault')}</Badge>
              </div>

              {/* Info */}
              <div className="space-y-1 text-xs text-gray-500 dark:text-gray-400">
                <div className="flex items-center gap-1.5">
                  <span className="font-medium w-12 shrink-0 text-gray-400">{t('cron.project')}</span>
                  <span className="truncate">{job.project}</span>
                </div>
                {job.prompt && (
                  <div className="flex items-start gap-1.5">
                    <span className="font-medium w-12 shrink-0 text-gray-400">{t('cron.prompt')}</span>
                    <span className="line-clamp-2">{job.prompt}</span>
                  </div>
                )}
                {job.exec && (
                  <div className="flex items-center gap-1.5">
                    <span className="font-medium w-12 shrink-0 text-gray-400">{t('cron.exec')}</span>
                    <code className="truncate text-xs">{job.exec}</code>
                  </div>
                )}
                {job.last_run && (
                  <div className="flex items-center gap-1.5 pt-1 border-t border-gray-100 dark:border-white/[0.04] mt-1">
                    <span className="font-medium w-12 shrink-0 text-gray-400">{t('cron.lastRun')}</span>
                    <span>{formatTime(job.last_run)}</span>
                  </div>
                )}
              </div>

              {job.last_error && (
                <div onClick={e => e.stopPropagation()}>
                  <ErrorNotice
                    title={t('cron.lastRunFailed')}
                    message={job.enabled ? t('cron.lastRunFailedHint') : ''}
                    error={job.last_error}
                    announce={false}
                    className="mt-3"
                  />
                </div>
              )}

              {/* Action buttons (top right) */}
              <div
                className="absolute top-3 right-3 flex items-center gap-1 opacity-0 group-hover:opacity-100 transition-opacity"
                onClick={e => e.stopPropagation()}
              >
                <button
                  onClick={() => handleTrigger(job)}
                  disabled={triggeringId === job.id}
                  className={cn(
                    'p-1.5 rounded-lg transition-colors',
                    'text-sky-500 hover:bg-sky-50 dark:hover:bg-sky-900/20 disabled:opacity-50 disabled:cursor-wait',
                  )}
                  title={t('cron.trigger')}
                  aria-label={`${t('cron.trigger')}: ${jobName(job)}`}
                >
                  <PlayIcon size={16} />
                </button>
                <button
                  onClick={() => handleToggleEnabled(job)}
                  className={cn(
                    'p-1.5 rounded-lg transition-colors',
                    job.enabled
                      ? 'text-emerald-500 hover:bg-emerald-50 dark:hover:bg-emerald-900/20'
                      : 'text-gray-400 hover:bg-gray-100 dark:hover:bg-white/[0.06]',
                  )}
                  title={t(job.enabled ? 'cron.turnOff' : 'cron.turnOn')}
                  aria-label={`${t(job.enabled ? 'cron.turnOff' : 'cron.turnOn')}: ${jobName(job)}`}
                >
                  <PowerIcon size={16} />
                </button>
                <button
                  onClick={() => setDeleteJob(job)}
                  className="p-1.5 rounded-lg text-red-400 hover:bg-red-50 dark:hover:bg-red-900/20 transition-colors"
                  title={t('cron.delete')}
                  aria-label={`${t('cron.delete')}: ${jobName(job)}`}
                >
                  <TrashIcon size={16} />
                </button>
              </div>
            </div>
          ))}
        </div>
      )}

      {/* Add / Edit modal */}
      <Modal
        open={showForm}
        onClose={() => setShowForm(false)}
        title={isEdit ? t('cron.editJob') : t('cron.add')}
        busy={saving}
      >
        <form noValidate onSubmit={e => { e.preventDefault(); handleSave(); }} className="space-y-4">
          <Select
            label={t('cron.project')}
            value={form.project}
            onChange={v => setForm({ ...form, project: v })}
            options={projectOptions}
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
            <Button variant="secondary" disabled={saving} onClick={() => setShowForm(false)}>{t('common.cancel')}</Button>
            <Button type="submit" loading={saving}>
              {isEdit ? t('common.save') : t('cron.add')}
            </Button>
          </ModalFooter>
        </form>
      </Modal>

      <ConfirmDialog
        open={deleteJob !== null}
        title={t('cron.deleteTitle')}
        confirmLabel={t('common.delete')}
        danger
        failedTitle={t('errors.delete')}
        onConfirm={async () => { await deleteCronJob(deleteJob!.id); fetchData(); }}
        onClose={() => setDeleteJob(null)}
      >
        {t('cron.deleteBody', { name: deleteJob && jobName(deleteJob) })}
      </ConfirmDialog>
    </div>
  );
}
