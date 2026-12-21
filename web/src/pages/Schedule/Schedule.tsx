import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useLocation } from 'react-router-dom';
import { PlusIcon } from '@phosphor-icons/react';
import Page from '@/components/Layout/Page';
import { Button, ConfirmDialog, LoadError, Loading, StaleNotice } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { deleteCronJob, listCronJobs, triggerCronJob, updateCronJob, type CronJob } from '@/api/cron';
import { listProjects } from '@/api/projects';
import { serverChanged } from '@/lib/refresh';
import { cn } from '@/lib/utils';
import { attempt } from '@/store/toast';
import JobForm from './JobForm';
import JobRow, { columns, jobName } from './JobRow';

async function loadJobs(signal: AbortSignal) {
  const [{ jobs }, { projects }] = await Promise.all([listCronJobs(undefined, signal), listProjects(signal)]);
  return { jobs: jobs || [], projects: (projects || []).map((p) => p.name).sort((a, b) => a.localeCompare(b)) };
}

const CHECK_EVERY_MS = 3000;

export default function Schedule() {
  const { t } = useTranslation();
  const { hash } = useLocation();
  const { data, error, stale, reload } = useLoad(loadJobs);
  // The open form: a job, null for a new one, or undefined when it is closed.
  const [editing, setEditing] = useState<CronJob | null>();
  const [deleting, setDeleting] = useState<CronJob | null>(null);
  const { running, finished, run } = useRuns(reload);

  // Home links to a failed job.
  const loaded = data !== undefined;
  useEffect(() => {
    if (loaded && hash) document.getElementById(decodeURIComponent(hash.slice(1)))?.scrollIntoView({ block: 'center' });
  }, [loaded, hash]);

  const add = (
    <Button onClick={() => setEditing(null)}><PlusIcon size={16} /> {t('cron.add')}</Button>
  );
  if (!data) {
    return <Page title={t('nav.schedule')} actions={add}>{error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />}</Page>;
  }

  return (
    <Page title={t('nav.schedule')} actions={add}>
      {stale && <StaleNotice className="mb-4" onRetry={reload} />}
      {data.jobs.length === 0 ? (
        <div className="flex flex-col items-center py-12 text-center">
          <p className="font-medium">{t('cron.noJobs')}</p>
          <p className="mt-1 max-w-sm text-ink-2">{t('cron.noJobsHint')}</p>
        </div>
      ) : (
        <>
          <div aria-hidden className={cn('hidden h-7 items-center gap-x-3 border-b border-line text-ui text-ink-3 lg:grid', columns)}>
            <span />
            <span>{t('cron.job')}</span>
            <span>{t('cron.schedule')}</span>
            <span>{t('cron.project')}</span>
            <span>{t('cron.lastRun')}</span>
          </div>
          <ul className="divide-y divide-line">
            {data.jobs.map((job) => (
              <JobRow
                key={job.id}
                job={job}
                running={job.id in running}
                onEdit={() => setEditing(job)}
                onRun={() => run(job)}
                onDelete={() => setDeleting(job)}
                onToggle={async () => {
                  if (await attempt(() => updateCronJob(job.id, { enabled: !job.enabled }), t('errors.action'))) await reload();
                }}
              />
            ))}
          </ul>
        </>
      )}
      <p role="status" className="sr-only">{finished}</p>

      {editing !== undefined && (
        <JobForm
          job={editing}
          projects={data.projects}
          onClose={() => setEditing(undefined)}
          onSaved={() => { setEditing(undefined); reload(); }}
        />
      )}
      <ConfirmDialog
        open={deleting !== null}
        title={t('cron.deleteTitle')}
        confirmLabel={t('common.delete')}
        danger
        failedTitle={t('errors.delete')}
        onConfirm={async () => { await deleteCronJob(deleting!.id); reload(); }}
        onClose={() => setDeleting(null)}
      >
        {t('cron.deleteBody', { name: deleting && jobName(deleting) })}
      </ConfirmDialog>
    </Page>
  );
}

/** Starts jobs and watches them until the server has written down the end of the run. */
function useRuns(reload: () => Promise<void>) {
  const { t } = useTranslation();
  // The last run of each running job before it was started: a different one means that it has finished.
  const [running, setRunning] = useState<Record<string, string>>({});
  const [finished, setFinished] = useState('');

  useEffect(() => {
    if (Object.keys(running).length === 0) return;
    const stop = new AbortController();
    const check = async () => {
      if (document.hidden) return;
      try {
        const jobs = (await listCronJobs(undefined, stop.signal)).jobs || [];
        const still = Object.entries(running).filter(([id, before]) => jobs.some((job) => job.id === id && job.last_run === before));
        if (stop.signal.aborted || still.length === Object.keys(running).length) return;
        await reload();
        serverChanged();
        const done = jobs.filter((job) => job.id in running && job.last_run !== running[job.id]);
        setFinished(done.map((job) => t('cron.runResult', { name: jobName(job), result: t(job.last_error ? 'cron.failed' : 'cron.succeeded') })).join(' '));
        setRunning(({ ...now }) => {
          for (const id of Object.keys(running)) if (!still.some(([other]) => other === id)) delete now[id];
          return now;
        });
      } catch {
        // Only the watching failed; the next check may work.
      }
    };
    const timer = setInterval(check, CHECK_EVERY_MS);
    return () => { stop.abort(); clearInterval(timer); };
  }, [running, reload, t]);

  const run = async (job: CronJob) => {
    setFinished('');
    setRunning((now) => ({ ...now, [job.id]: job.last_run }));
    if (await attempt(() => triggerCronJob(job.id), t('errors.action'))) return;
    setRunning(({ [job.id]: _, ...rest }) => rest);
  };

  return { running, finished, run };
}
