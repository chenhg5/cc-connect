import { useEffect, useState } from 'react';
import { listCronJobs } from '@/api/cron';
import { listProjects } from '@/api/projects';
import { listSessionsOf, type Session } from '@/api/sessions';
import { getStatus } from '@/api/status';
import { onRefresh, onServerChange } from '@/lib/refresh';

export interface NavProject {
  name: string;
  /** When a chat of this project last changed; undefined if that isn't known. */
  lastActive?: string;
  /** Its latest chats, newest first. */
  chats?: Session[];
}

export interface NavServer {
  reachable: boolean;
  version?: string;
  /** In seconds. */
  uptime: number;
  /** How many chat apps report a problem. */
  problems: number;
}

export interface NavStatus {
  projects: NavProject[];
  failedJobs: number;
  /** Undefined until the first answer. */
  server?: NavServer;
}

const CHATS_SHOWN = 3;
const EVERY_MS = 60_000;
// The sidebar is only shown from this width on; a phone doesn't need what it lists.
const SIDEBAR_QUERY = '(min-width: 768px)';

async function loadFailedJobs(signal: AbortSignal) {
  const { jobs } = await listCronJobs(undefined, signal);
  return (jobs || []).filter((job) => job.enabled && job.last_error).length;
}

async function loadServer(signal: AbortSignal): Promise<NavServer> {
  try {
    const { version, uptime_seconds: uptime, degraded_platforms: degraded } = await getStatus(signal);
    return { reachable: true, version: version?.replace(/^v/, ''), uptime: uptime || 0, problems: new Set(degraded?.map((app) => app.name)).size };
  } catch {
    return { reachable: false, uptime: 0, problems: 0 };
  }
}

async function loadProjects(signal: AbortSignal): Promise<NavProject[]> {
  const { projects } = await listProjects(signal);
  // The server sends them in a different order each time.
  const names = (projects || []).map(({ name }) => name).sort((a, b) => a.localeCompare(b));
  const changed = (s: Session) => s.updated_at || s.created_at || '';
  return (await listSessionsOf(names, signal)).map(({ project: name, sessions, error }) => {
    if (error !== undefined) return { name };
    const newest = sessions.sort((a, b) => changed(b).localeCompare(changed(a)));
    return { name, lastActive: newest[0] && changed(newest[0]), chats: newest.slice(0, CHATS_SHOWN) };
  });
}

/**
 * What the navigation shows about projects and jobs. It is loaded again every minute, on Refresh and after a change.
 * While the page is hidden nothing is loaded; that is made up for when it is shown. A failure keeps the last answer and stays silent: the pages report it.
 */
export function useNavStatus(): NavStatus {
  const [status, setStatus] = useState<NavStatus>({ projects: [], failedJobs: 0 });

  useEffect(() => {
    const sidebar = window.matchMedia(SIDEBAR_QUERY);
    let running = new AbortController();
    const load = async () => {
      if (document.hidden) return;
      running.abort();
      const { signal } = running = new AbortController();
      const [failedJobs, projects, server] = await Promise.allSettled([
        loadFailedJobs(signal),
        sidebar.matches ? loadProjects(signal) : Promise.reject(new Error('not shown')),
        sidebar.matches ? loadServer(signal) : undefined,
      ]);
      if (signal.aborted) return;
      setStatus((old) => ({
        failedJobs: failedJobs.status === 'fulfilled' ? failedJobs.value : old.failedJobs,
        projects: projects.status === 'fulfilled' ? projects.value : old.projects,
        server: (server.status === 'fulfilled' && server.value) || old.server,
      }));
    };

    load();
    const timer = setInterval(load, EVERY_MS);
    document.addEventListener('visibilitychange', load);
    sidebar.addEventListener('change', load);
    const stops = [onRefresh(load), onServerChange(load)];
    return () => {
      running.abort();
      clearInterval(timer);
      document.removeEventListener('visibilitychange', load);
      sidebar.removeEventListener('change', load);
      stops.forEach((stop) => stop());
    };
  }, []);

  return status;
}
