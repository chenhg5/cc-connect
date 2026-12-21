import type { CronJob } from '@/api/cron';

export const jobName = (job: CronJob) => job.description || job.id;
