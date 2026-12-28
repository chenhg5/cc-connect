import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import { jobName } from '@/lib/jobName';
import Page from '@/components/Layout/Page';
import LiveUsagePanel from '@/components/LiveUsage';
import ChatRow, { newestFirst } from '@/components/ChatRow';
import Problem from '@/components/Problem';
import ProjectRow from '@/components/ProjectRow';
import { Button, EmptyState, List, LoadError, Loading, More, Section, StaleNotice } from '@/components/ui';
import { buttonClass } from '@/components/ui/Button';
import { useLoad } from '@/hooks/useLoad';
import { ApiError } from '@/api/client';
import { listCronJobs, type CronJob } from '@/api/cron';
import { listProjects } from '@/api/projects';
import { listSessions } from '@/api/sessions';
import { getStatus } from '@/api/status';
import { formatDuration } from '@/lib/duration';
import { appName, isChatApp } from '@/lib/names';
import { jobPath } from '@/lib/paths';

const MAX_CHATS = 6;
const MAX_PROJECTS = 6;

/** The jobs whose last run failed, or the error if they can't be read. */
async function loadFailedJobs(signal: AbortSignal): Promise<{ failed: CronJob[]; error?: unknown }> {
  try {
    const { jobs } = await listCronJobs(undefined, signal);
    return { failed: (jobs || []).filter((job) => job.enabled && job.last_error) };
  } catch (error) {
    // Scheduling is switched off on this server.
    if (error instanceof ApiError && error.status === 503) return { failed: [] };
    return { failed: [], error };
  }
}

/** One entry for each chat app. Several projects can use the same one, and the server lists it for each of them. */
function byApp(degraded: { name: string; reason: string; since: string }[]) {
  const apps = new Map<string, { name: string; reasons: Set<string>; since: string }>();
  for (const { name, reason, since } of degraded) {
    const app = apps.get(name) ?? { name, reasons: new Set(), since };
    app.reasons.add(reason);
    if (new Date(since) < new Date(app.since)) app.since = since;
    apps.set(name, app);
  }
  return [...apps.values()].map(({ reasons, ...app }) => ({ ...app, reason: [...reasons].filter(Boolean).join('\n') }));
}

async function loadHome(signal: AbortSignal) {
  const [status, { projects }, jobs] = await Promise.all([getStatus(signal), listProjects(signal), loadFailedJobs(signal)]);
  const unreadable: { project: string; error: unknown }[] = [];
  const chats = await Promise.all((projects || []).map(async ({ name }) => {
    try {
      const { sessions } = await listSessions(name, signal);
      return (sessions || []).map((session) => ({ ...session, project: name }));
    } catch (error) {
      unreadable.push({ project: name, error });
      return [];
    }
  }));
  return {
    status,
    jobs,
    unreadable,
    // The server sends them in a different order each time.
    projects: (projects || []).sort((a, b) => a.name.localeCompare(b.name)),
    chats: chats.flat().sort(newestFirst).slice(0, MAX_CHATS),
  };
}

export default function Home() {
  const { t, i18n } = useTranslation();
  const { data, error, stale, reload } = useLoad(loadHome);

  if (!data) {
    return <Page title={t('nav.home')} subtitle={t('nav.about.home')}>{error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />}</Page>;
  }
  const { status, jobs, unreadable, projects, chats } = data;
  const apps = (status.connected_platforms || []).filter(isChatApp);
  const degraded = byApp(status.degraded_platforms || []);
  const retry = <Button variant="secondary" size="sm" onClick={reload}>{t('setup.retry')}</Button>;

  return (
    <Page
      title={t('nav.home')}
      subtitle={t('home.running', {
        time: formatDuration(status.uptime_seconds, i18n.language),
        projects: t('home.projects', { count: projects.length }),
        apps: t('home.apps', { count: apps.length }),
      })}
    >
      <LiveUsagePanel />
      {stale && <StaleNotice onRetry={reload} />}

      {(jobs.failed.length > 0 || jobs.error !== undefined || degraded.length > 0 || unreadable.length > 0) && (
        <Section title={t('home.attention')}>
          <List>
            {degraded.map(({ name, reason, since }) => (
              <Problem key={name} title={t('home.appProblem', { app: appName(name) })} hint={t('home.appProblemHint')} error={reason} time={since} />
            ))}
            {jobs.failed.map((job) => (
              <Problem
                key={job.id}
                title={t('home.jobFailed', { name: jobName(job) })}
                hint={t('cron.lastRunFailedHint')}
                error={job.last_error}
                time={job.last_run}
                action={<Link to={jobPath(job.id)} className={buttonClass('secondary', 'sm')}>{t('home.openSchedule')}</Link>}
              />
            ))}
            {jobs.error !== undefined && <Problem title={t('home.jobsUnknown')} error={jobs.error} action={retry} />}
            {unreadable.map(({ project, error: reason }) => (
              <Problem key={project} title={t('home.chatsUnknown', { project })} error={reason} action={retry} />
            ))}
          </List>
        </Section>
      )}

      {projects.length === 0 ? (
        <EmptyState
          title={t('home.noProjects')}
          hint={t('home.noProjectsHint')}
          action={<Link to="/projects" className={buttonClass('primary', 'md')}>{t('setup.addProject')}</Link>}
        />
      ) : (
        <>
          <Section title={t('home.recentChats')} actions={<More to="/chats">{t('home.allChats')}</More>}>
            {chats.length === 0
              ? <EmptyState title={t('sessions.noSessions')} hint={t('home.noChats')} />
              : <List>{chats.map((chat) => <ChatRow key={`${chat.project}/${chat.id}`} chat={chat} showProject />)}</List>}
          </Section>
          <Section title={t('nav.projects')} actions={<More to="/projects">{t('home.allProjects')}</More>}>
            <List>{projects.slice(0, MAX_PROJECTS).map((project) => <ProjectRow key={project.name} project={project} />)}</List>
          </Section>
        </>
      )}
    </Page>
  );
}
