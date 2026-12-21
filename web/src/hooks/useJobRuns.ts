import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { listCronJobs, triggerCronJob, type CronJob } from '@/api/cron';
import { jobName } from '@/lib/jobName';
import { serverChanged } from '@/lib/refresh';
import { attempt } from '@/store/toast';

const SOON_MS = 3_000;
const LATER_MS = 10_000;
/** After this time the checks come less often. */
const SOON_FOR_MS = 60_000;
/** How long a run is watched. It may well take longer: the server allows 30 minutes unless the job says otherwise. */
const WATCH_MS = 10 * 60_000;
const REQUEST_MS = 15_000;
const MAX_FAILED_CHECKS = 5;

interface Run {
  /** The job's last run before this one: a different one means that this one has finished. */
  before: string;
  /** For how long it has been watched. Time in a hidden tab doesn't count. */
  watched: number;
}

const wait = (ms: number, signal: AbortSignal) => new Promise<void>((resolve) => {
  if (signal.aborted) return resolve();
  const timer = setTimeout(resolve, ms);
  signal.addEventListener('abort', () => { clearTimeout(timer); resolve(); }, { once: true });
});

const untilVisible = (signal: AbortSignal) => new Promise<void>((resolve) => {
  if (!document.hidden || signal.aborted) return resolve();
  const check = () => {
    if (document.hidden && !signal.aborted) return;
    document.removeEventListener('visibilitychange', check);
    signal.removeEventListener('abort', check);
    resolve();
  };
  document.addEventListener('visibilitychange', check);
  signal.addEventListener('abort', check);
});

/** Reads the jobs, but gives up when that takes too long. */
async function readJobs(signal: AbortSignal) {
  const request = new AbortController();
  const stop = () => request.abort();
  signal.addEventListener('abort', stop);
  const timer = setTimeout(stop, REQUEST_MS);
  try {
    return (await listCronJobs(undefined, request.signal)).jobs || [];
  } finally {
    clearTimeout(timer);
    signal.removeEventListener('abort', stop);
  }
}

/**
 * Starts jobs, each only once at a time, and watches them until the server has written down the end of the run.
 * The watching ends in any case: after `WATCH_MS`, or when it fails several times in a row. Then the result is unknown.
 */
export function useJobRuns(reload: () => Promise<void>) {
  const { t } = useTranslation();
  // The truth, which a second click sees at once; the state is a copy to show.
  const runs = useRef(new Map<string, Run>());
  const [running, setRunning] = useState<string[]>([]);
  // The last run before the one with an unknown result.
  const [unknown, setUnknown] = useState<Record<string, string>>({});
  const [message, setMessage] = useState('');
  const now = useRef({ t, reload });
  now.current = { t, reload };
  const active = running.length > 0;

  const end = useCallback((ids: string[]) => {
    ids.forEach((id) => runs.current.delete(id));
    setRunning([...runs.current.keys()]);
  }, []);

  useEffect(() => {
    if (!active) return;
    const stop = new AbortController();
    const { signal } = stop;

    const watch = async () => {
      let failed = 0;
      while (!signal.aborted && runs.current.size > 0) {
        await untilVisible(signal);
        const since = Date.now();
        const soon = [...runs.current.values()].some((run) => run.watched < SOON_FOR_MS);
        await wait(soon ? SOON_MS : LATER_MS, signal);
        if (signal.aborted) return;
        // Hidden in the meantime: goes on when the page is visible again.
        if (document.hidden) continue;

        const watched = [...runs.current];
        let jobs: CronJob[] | undefined;
        try {
          jobs = await readJobs(signal);
          failed = 0;
        } catch {
          failed++;
        }
        if (signal.aborted) return;

        const finished = jobs ? watched.filter(([id, run]) => !jobs.some((job) => job.id === id && job.last_run === run.before)) : [];
        if (jobs && finished.length > 0) {
          await Promise.race([now.current.reload(), wait(REQUEST_MS, signal)]);
          if (signal.aborted) return;
          serverChanged();
          const { t } = now.current;
          setMessage(finished.flatMap(([id]) => jobs.find((job) => job.id === id) ?? [])
            .map((job) => t('cron.runResult', { name: jobName(job), result: t(job.last_error ? 'cron.failed' : 'cron.succeeded') })).join(' '));
          end(finished.map(([id]) => id));
        }

        const passed = Date.now() - since;
        for (const [, run] of watched) run.watched += passed;
        const lost = [...runs.current].filter(([, run]) => failed >= MAX_FAILED_CHECKS || run.watched >= WATCH_MS);
        if (lost.length > 0) {
          setUnknown((old) => ({ ...old, ...Object.fromEntries(lost.map(([id, run]) => [id, run.before])) }));
          end(lost.map(([id]) => id));
        }
      }
    };
    watch();
    return () => stop.abort();
  }, [active, end]);

  /** Every way to start a job goes through here. */
  const run = async (job: CronJob) => {
    if (runs.current.has(job.id)) return;
    runs.current.set(job.id, { before: job.last_run, watched: 0 });
    setRunning([...runs.current.keys()]);
    setUnknown(({ [job.id]: _, ...rest }) => rest);
    setMessage('');
    if (!await attempt(() => triggerCronJob(job.id), t('errors.action'))) end([job.id]);
  };

  return {
    run,
    message,
    isRunning: (job: CronJob) => running.includes(job.id),
    /** Until the page has loaded a newer run. */
    isUnknown: (job: CronJob) => job.id in unknown && unknown[job.id] === job.last_run,
  };
}
