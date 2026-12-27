import { create } from 'zustand';
import type { CronJob } from '@/api/cron';

export interface Run {
  /** The job's last run before this one: a different one means that this one has finished. */
  before: string;
  /** For how long it has been watched. Time in a hidden tab doesn't count. */
  watched: number;
  /** Nobody watches it any more. It may still be running. */
  unknown?: boolean;
}

interface JobRuns {
  runs: Record<string, Run>;
  set: (id: string, run: Run) => void;
  forget: (id: string) => void;
}

/** The runs started here whose end hasn't been seen, by job. They are kept while other pages are open. */
export const useJobRunStore = create<JobRuns>((set) => ({
  runs: {},
  set: (id, run) => set(({ runs }) => ({ runs: { ...runs, [id]: run } })),
  forget: (id) => set(({ runs: { [id]: _, ...runs } }) => ({ runs })),
}));

/** The run of a job, unless the job shows a newer result. */
export function openRun(runs: Record<string, Run>, job: CronJob): Run | undefined {
  const run = runs[job.id];
  return run?.before === job.last_run ? run : undefined;
}
