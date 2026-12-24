import type { CronJob } from '@/api/cron';
import { messagePreview } from './chatText';

/** The name of a job. Without one, the start of what it runs. */
export const jobName = (job: Pick<CronJob, 'id' | 'description' | 'prompt' | 'exec'>) =>
  job.description || messagePreview(job.prompt || job.exec || '', 60) || job.id;
