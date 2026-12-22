import { useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { CircleNotchIcon, PencilSimpleIcon, PlayIcon, TrashIcon, WarningCircleIcon } from '@phosphor-icons/react';
import { Button, ErrorDetails, Menu, Switch } from '@/components/ui';
import type { CronJob } from '@/api/cron';
import { describeCron } from '@/lib/schedule';
import { jobName } from '@/lib/jobName';
import { jobAnchor } from '@/lib/paths';
import { shortTime } from '@/lib/shortTime';
import { cn } from '@/lib/utils';

// Side by side when there is room: switch, job, schedule, project, last run, buttons.
export const columns = 'lg:grid-cols-[34px_minmax(0,1fr)_minmax(0,176px)_minmax(0,112px)_104px_116px]';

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
  const schedule = describeCron(job.cron_expr, t, i18n.language);
  const lastRun = shortTime(job.last_run, i18n.language);

  const toggle = async () => {
    if (toggling.current) return;
    toggling.current = true;
    await onToggle();
    toggling.current = false;
  };

  return (
    <li id={jobAnchor(job.id)}>
      <div className={cn(
        'relative -mx-2 grid grid-cols-[44px_minmax(0,1fr)_auto] items-center gap-x-3 rounded-md px-2 py-2.5 transition-colors duration-100 hover:bg-hover md:grid-cols-[34px_minmax(0,1fr)_auto]',
        columns,
      )}>
        <div className="relative z-10 flex self-start pt-1.5 lg:self-center lg:pt-0">
          <Switch checked={job.enabled} onChange={toggle} aria-label={t('cron.runOnSchedule', { name })} />
        </div>

        <div className="min-w-0">
          <button
            type="button"
            onClick={onEdit}
            // Covers the whole row.
            className="block max-w-full truncate rounded text-left font-medium after:absolute after:inset-0"
          >
            {name}
          </button>
          {/* A job without a name already shows this as its name. */}
          {job.description && (
            <p className={cn('truncate text-ui text-ink-2', job.exec && 'font-mono text-xs leading-[18px]')}>{job.prompt || job.exec}</p>
          )}
          <p className="mt-0.5 flex flex-wrap gap-x-3 text-ui text-ink-2 lg:hidden">
            <span>{schedule}</span>
            <span className="truncate">{job.project}</span>
          </p>
          <div className="mt-0.5 lg:hidden">{!unknown && <LastRun job={job} running={running} time={lastRun} />}</div>
        </div>

        <span className={cn('hidden text-ui lg:block', !job.enabled && 'text-ink-2')}>{schedule}</span>
        <span className="hidden truncate text-ui text-ink-2 lg:block">{job.project}</span>
        <div className="hidden lg:block">{!unknown && <LastRun job={job} running={running} time={lastRun} />}</div>

        <div className="relative z-10 flex items-center justify-end gap-1 self-start lg:self-center">
          <Button variant="secondary" size="sm" disabled={running} onClick={onRun} aria-label={`${t('cron.trigger')}: ${name}`} className="max-md:hidden">
            {t('cron.trigger')}
          </Button>
          <Menu
            label={t('cron.moreActions', { name })}
            items={[
              { label: t('cron.trigger'), icon: <PlayIcon size={16} />, onSelect: onRun, phoneOnly: true, disabled: running },
              { label: t('common.edit'), icon: <PencilSimpleIcon size={16} />, onSelect: onEdit },
              { label: t('common.delete'), icon: <TrashIcon size={16} />, onSelect: onDelete, danger: true },
            ]}
          />
        </div>

        {unknown && (
          <p className="col-start-2 text-ui text-ink-2 lg:col-end-[-1]">{t('cron.resultUnknown')}</p>
        )}
        {job.last_error && !running && !unknown && (
          <div className="relative z-10 col-start-2 justify-self-start lg:col-end-[-1]">
            <ErrorDetails error={job.last_error} />
          </div>
        )}
      </div>
    </li>
  );
}

function LastRun({ job, running, time }: { job: CronJob; running: boolean; time: string }) {
  const { t } = useTranslation();
  if (running) {
    return (
      <span className="flex items-center gap-1 text-ui text-ink-2">
        <CircleNotchIcon size={16} className="animate-spin" /> {t('cron.running')}
      </span>
    );
  }
  if (!time && !job.last_error) return <span className="text-ui text-ink-3">{t('cron.neverRun')}</span>;
  return (
    <span className="flex gap-x-2 text-ui lg:block">
      {job.last_error ? (
        <span className="flex items-center gap-1 font-medium text-bad"><WarningCircleIcon size={16} /> {t('cron.failed')}</span>
      ) : (
        <span className="block text-ink-2">{t('cron.succeeded')}</span>
      )}
      {time && <time dateTime={job.last_run} className="block text-ink-3">{time}</time>}
    </span>
  );
}
