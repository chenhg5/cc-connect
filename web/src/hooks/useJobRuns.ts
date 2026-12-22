import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { listCronJobs, triggerCronJob, type CronJob } from '@/api/cron';
import { jobName } from '@/lib/jobName';
import { serverChanged } from '@/lib/refresh';
import { openRun, useJobRunStore } from '@/store/jobRuns';
import { attempt } from '@/store/toast';

const SOON_MS = 3_000;
const LATER_MS = 10_000;
/** After this time the checks come less often. */
const SOON_FOR_MS = 60_000;
/** How long a run is watched. It may well take longer: the server allows 30 minutes unless the job says otherwise. */
const WATCH_MS = 10 * 60_000;
const REQUEST_MS = 15_000;
const MAX_FAILED_CHECKS = 5;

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
 * The watching ends in any case: after `WATCH_MS`, or when it fails several times in a row. Then the result is unknown,
 * and as the run may still be going, `run` asks before it starts another one.
 */
export function useJobRuns(reload: () => Promise<unknown>) {
  const { t } = useTranslation();
  const runs = useJobRunStore((s) => s.runs);
  const [message, setMessage] = useState('');
  const [asking, setAsking] = useState<CronJob | null>(null);
  const now = useRef({ t, reload });
  now.current = { t, reload };
  const active = Object.values(runs).some((run) => !run.unknown);

  useEffect(() => {
    if (!active) return;
    const stop = new AbortController();
    const { signal } = stop;
    const store = useJobRunStore.getState;
    const watchedRuns = () => Object.entries(store().runs).filter(([, run]) => !run.unknown);

    const watch = async () => {
      let failed = 0;
      while (!signal.aborted) {
        await untilVisible(signal);
        const since = Date.now();
        const soon = watchedRuns().some(([, run]) => run.watched < SOON_FOR_MS);
        await wait(soon ? SOON_MS : LATER_MS, signal);
        if (signal.aborted) return;
        // Hidden in the meantime: goes on when the page is visible again.
        if (document.hidden) continue;

        const watched = watchedRuns();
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
          finished.forEach(([id]) => store().forget(id));
        }

        const passed = Date.now() - since;
        for (const [id, run] of watched) {
          // It has finished, or it couldn't be started after all.
          if (store().runs[id] !== run) continue;
          const time = run.watched + passed;
          store().set(id, { ...run, watched: time, unknown: failed >= MAX_FAILED_CHECKS || time >= WATCH_MS });
        }
      }
    };
    watch();
    return () => stop.abort();
  }, [active]);

  const start = async (job: CronJob) => {
    const { runs: current, set, forget } = useJobRunStore.getState();
    const earlier = openRun(current, job);
    if (earlier && !earlier.unknown) return;
    // At once, so that a second click finds it.
    set(job.id, { before: job.last_run, watched: 0 });
    setMessage('');
    if (await attempt(() => triggerCronJob(job.id), t('errors.action'))) return;
    // The earlier run may still be going.
    if (earlier) set(job.id, earlier);
    else forget(job.id);
  };

  /** Every way to start a job goes through here. */
  const run = (job: CronJob) => {
    if (openRun(useJobRunStore.getState().runs, job)?.unknown) setAsking(job);
    else start(job);
  };

  return {
    run,
    message,
    isRunning: (job: CronJob) => { const run = openRun(runs, job); return run !== undefined && !run.unknown; },
    isUnknown: (job: CronJob) => openRun(runs, job)?.unknown === true,
    /** The job to ask about, because its last run may still be going. */
    asking,
    runAgain: () => { if (asking) start(asking); },
    closeQuestion: () => setAsking(null),
  };
}
