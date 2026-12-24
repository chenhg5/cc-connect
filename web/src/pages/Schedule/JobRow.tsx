import { useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, ErrorDetails, Menu, Row, Spinner, Status, Switch } from '@/components/ui';
import type { CronJob } from '@/api/cron';
import { describeCron } from '@/lib/schedule';
import { jobName } from '@/lib/jobName';
import { jobAnchor } from '@/lib/paths';
import { shortTime } from '@/lib/shortTime';

interface Props {
  job: CronJob;
  running: boolean;
  /** It was started, but nobody knows how it ended. */
  unknown: boolean;
  onEdit: () => void;
  onRun: () => void;
  onDelete: () => void;
  onToggle: () => Promise<unknown>;
}

/** One job. A click anywhere but on its controls opens it. */
export default function JobRow({ job, running, unknown, onEdit, onRun, onDelete, onToggle }: Props) {
  const { t, i18n } = useTranslation();
  const toggling = useRef(false);
  const name = jobName(job);
  const lastRun = unknown ? null : <LastRun job={job} running={running} time={shortTime(job.last_run, i18n.language)} />;

  const toggle = async () => {
    if (toggling.current) return;
    toggling.current = true;
    await onToggle();
    toggling.current = false;
  };

  return (
    <Row
      id={jobAnchor(job.id)}
      start={<Switch checked={job.enabled} onChange={toggle} aria-label={t('cron.runOnSchedule', { name })} />}
      title={name}
      onClick={onEdit}
      detail={(
        <span className="flex gap-3">
          <span>{describeCron(job.cron_expr, t, i18n.language)}</span>
          <span className="truncate text-ink-3">{job.project}</span>
        </span>
      )}
      meta={lastRun && <div className="max-lg:hidden">{lastRun}</div>}
      actions={(
        <>
          <Button variant="secondary" size="sm" disabled={running} onClick={onRun} aria-label={`${t('cron.trigger')}: ${name}`} className="ml-3 max-md:hidden">
            {t('cron.trigger')}
          </Button>
          <Menu
            label={t('cron.moreActions', { name })}
            items={[
              { label: t('cron.trigger'), onSelect: onRun, phoneOnly: true, disabled: running },
              { label: t('common.edit'), onSelect: onEdit },
              { label: t('common.delete'), onSelect: onDelete, danger: true },
            ]}
          />
        </>
      )}
    >
      {lastRun && <div className="mt-0.5 lg:hidden">{lastRun}</div>}
      {unknown && <p className="text-ui text-ink-2">{t('cron.resultUnknown')}</p>}
      {job.last_error && !running && !unknown && <ErrorDetails error={job.last_error} className="relative z-[1] w-fit" />}
    </Row>
  );
}

function LastRun({ job, running, time }: { job: CronJob; running: boolean; time: string }) {
  const { t } = useTranslation();
  if (running) return <span className="inline-flex items-center gap-1.5 text-ui text-ink-2"><Spinner /> {t('cron.running')}</span>;
  if (!time && !job.last_error) return <span className="text-ui text-ink-3">{t('cron.neverRun')}</span>;
  return (
    <span className="flex items-center gap-3 text-ui">
      <Status tone={job.last_error ? 'bad' : 'ok'}>{t(job.last_error ? 'cron.failed' : 'cron.succeeded')}</Status>
      {time && <time dateTime={job.last_run} className="text-ink-3 lg:min-w-16">{time}</time>}
    </span>
  );
}
