import { useCallback, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, EmptyState, ErrorNotice, FieldRow, Fields, Input, LoadError, Loading, Modal, ModalFooter, Section, StaleNotice, Status } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { getHeartbeat, pauseHeartbeat, resumeHeartbeat, setHeartbeatInterval, triggerHeartbeat } from '@/api/heartbeat';
import { messageTime } from '@/lib/shortTime';
import { attempt } from '@/store/toast';

/** How the regular check-in with the agent is doing. It is set up in the config file. */
export default function ProjectHeartbeat({ project }: { project: string }) {
  const { t, i18n } = useTranslation();
  const load = useCallback((signal: AbortSignal) => getHeartbeat(project, signal), [project]);
  const { data, error, stale, reload } = useLoad(load);
  const [editing, setEditing] = useState(false);

  if (!data && error === undefined) return <Loading rows={4} />;
  if (!data) return <LoadError error={error} onRetry={reload} />;
  if (!data.enabled) return <EmptyState title={t('heartbeat.off')} hint={t('heartbeat.offHint')} />;

  const act = async (action: () => Promise<unknown>) => {
    if (await attempt(action, t('errors.action'))) await reload();
  };
  const fact = (label: string, value: string | number) => <FieldRow label={label}><span className="text-ui text-ink-2">{value}</span></FieldRow>;

  return (
    <>
      {stale && <StaleNotice onRetry={reload} />}
      <Section
        title={t('heartbeat.title')}
        actions={(
          <>
            <Button variant="secondary" size="sm" onClick={() => act(() => (data.paused ? resumeHeartbeat(project) : pauseHeartbeat(project)))}>
              {t(data.paused ? 'heartbeat.resume' : 'heartbeat.pause')}
            </Button>
            <Button variant="secondary" size="sm" onClick={() => act(() => triggerHeartbeat(project))}>{t('heartbeat.trigger')}</Button>
          </>
        )}
      >
        <Fields>
          <FieldRow label={t('heartbeat.status')}>
            <Status tone={data.paused ? 'off' : 'ok'}>{t(data.paused ? 'heartbeat.paused' : 'heartbeat.running')}</Status>
          </FieldRow>
          <FieldRow label={t('heartbeat.interval')}>
            <span className="flex items-center gap-3 text-ui text-ink-2">
              {t('cron.presets.everyMinutes', { n: data.interval_mins })}
              <Button variant="secondary" size="sm" onClick={() => setEditing(true)}>{t('heartbeat.setInterval')}</Button>
            </span>
          </FieldRow>
          {fact(t('heartbeat.lastRun'), messageTime(data.last_run, i18n.language).trim() || t('cron.neverRun'))}
          {fact(t('heartbeat.runCount'), data.run_count)}
          {fact(t('heartbeat.errorCount'), data.error_count)}
          {fact(t('heartbeat.skippedBusy'), data.skipped_busy)}
        </Fields>
      </Section>
      {data.last_error && <ErrorNotice title={t('cron.lastRunFailed')} message="" error={data.last_error} announce={false} />}
      {editing && (
        <IntervalDialog
          minutes={data.interval_mins}
          onClose={() => setEditing(false)}
          onSave={async (minutes) => { await setHeartbeatInterval(project, minutes); setEditing(false); reload(); }}
        />
      )}
    </>
  );
}

function IntervalDialog({ minutes, onClose, onSave }: { minutes: number; onClose: () => void; onSave: (minutes: number) => Promise<void> }) {
  const { t } = useTranslation();
  const [value, setValue] = useState(String(minutes || 30));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const valid = parseInt(value, 10) > 0;

  const save = async () => {
    if (!valid) return;
    setSaving(true);
    setError(null);
    try {
      await onSave(parseInt(value, 10));
    } catch (e) {
      setError(e);
      setSaving(false);
    }
  };

  return (
    <Modal open onClose={onClose} busy={saving} title={t('heartbeat.interval')} className="md:max-w-sm">
      <form noValidate onSubmit={(e) => { e.preventDefault(); save(); }} className="space-y-4">
        <Input label={t('heartbeat.minutes')} type="number" min={1} value={value} onChange={(e) => setValue(e.target.value)} />
        {error !== null && <ErrorNotice title={t('errors.save')} error={error} />}
        <ModalFooter>
          <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
          <Button type="submit" loading={saving} disabled={!valid}>{t('common.save')}</Button>
        </ModalFooter>
      </form>
    </Modal>
  );
}
