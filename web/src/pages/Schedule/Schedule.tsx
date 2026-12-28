import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useLocation } from 'react-router-dom';
import Page from '@/components/Layout/Page';
import { Button, ConfirmDialog, EmptyState, List, LoadError, Loading, StaleNotice } from '@/components/ui';
import { useJobRuns } from '@/hooks/useJobRuns';
import { useLoad } from '@/hooks/useLoad';
import { deleteCronJob, listCronJobs, updateCronJob, type CronJob } from '@/api/cron';
import { listProjects } from '@/api/projects';
import { jobName } from '@/lib/jobName';
import { attempt } from '@/store/toast';
import JobForm from './JobForm';
import JobRow from './JobRow';

async function loadJobs(signal: AbortSignal) {
  const [{ jobs }, { projects }] = await Promise.all([listCronJobs(undefined, signal), listProjects(signal)]);
  return { jobs: jobs || [], projects: (projects || []).map((p) => p.name).sort((a, b) => a.localeCompare(b)) };
}

export default function Schedule() {
  const { t } = useTranslation();
  const { hash } = useLocation();
  const { data, error, stale, reload } = useLoad(loadJobs);
  // The open form: a job, null for a new one, or undefined when it is closed.
  const [editing, setEditing] = useState<CronJob | null>();
  const [deleting, setDeleting] = useState<CronJob | null>(null);
  const { run, message, isRunning, isUnknown, asking, runAgain, closeQuestion } = useJobRuns(reload);

  // Home links to a failed job.
  const loaded = data !== undefined;
  useEffect(() => {
    if (loaded && hash) document.getElementById(decodeURIComponent(hash.slice(1)))?.scrollIntoView({ block: 'center' });
  }, [loaded, hash]);

  const add = (
    <Button disabled={!data} onClick={() => setEditing(null)}>{t('cron.add')}</Button>
  );
  if (!data) {
    return <Page title={t('nav.schedule')} subtitle={t('nav.about.schedule')} actions={add}>{error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />}</Page>;
  }

  return (
    <Page title={t('nav.schedule')} subtitle={t('nav.about.schedule')} actions={add}>
      {stale && <StaleNotice onRetry={reload} />}
      {data.jobs.length === 0 ? (
        <EmptyState title={t('cron.noJobs')} hint={t('cron.noJobsHint')} />
      ) : (
        <List>
          {data.jobs.map((job) => (
            <JobRow
              key={job.id}
              job={job}
              running={isRunning(job)}
              unknown={isUnknown(job)}
              onEdit={() => setEditing(job)}
              onRun={() => run(job)}
              onDelete={() => setDeleting(job)}
              onToggle={async () => {
                if (await attempt(() => updateCronJob(job.id, { enabled: !job.enabled }), t('errors.action'))) await reload();
              }}
            />
          ))}
        </List>
      )}
      <p role="status" className="sr-only">{message} {data.jobs.some(isUnknown) && t('cron.resultUnknown')}</p>

      {editing !== undefined && (
        <JobForm
          job={editing}
          projects={data.projects}
          onClose={() => setEditing(undefined)}
          onSaved={() => { setEditing(undefined); reload(); }}
        />
      )}
      <ConfirmDialog
        open={asking !== null}
        title={t('cron.runAgainTitle')}
        confirmLabel={t('cron.runAgain')}
        danger
        onConfirm={async () => runAgain()}
        onClose={closeQuestion}
      >
        {t('cron.runAgainBody', { name: asking && jobName(asking) })}
      </ConfirmDialog>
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
