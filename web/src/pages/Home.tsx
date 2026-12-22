import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import { WarningCircleIcon } from '@phosphor-icons/react';
import { jobName } from '@/lib/jobName';
import Page from '@/components/Layout/Page';
import { Button, ErrorDetails, LoadError, Loading, StaleNotice } from '@/components/ui';
import { buttonClass } from '@/components/ui/Button';
import { useLoad } from '@/hooks/useLoad';
import { ApiError } from '@/api/client';
import { listCronJobs, type CronJob } from '@/api/cron';
import { listProjects, type ProjectSummary } from '@/api/projects';
import { listSessions, type Session } from '@/api/sessions';
import { getStatus } from '@/api/status';
import { chatTitle, messagePreview } from '@/lib/chatText';
import { formatDuration } from '@/lib/duration';
import { agentName, appName, isChatApp } from '@/lib/names';
import { chatPath, jobPath, projectPath } from '@/lib/paths';
import { shortTime } from '@/lib/shortTime';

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
  const updated = (session: Session) => new Date(session.updated_at || session.created_at).getTime() || 0;
  return {
    status,
    jobs,
    unreadable,
    // The server sends them in a different order each time.
    projects: (projects || []).sort((a, b) => a.name.localeCompare(b.name)),
    chats: chats.flat().sort((a, b) => updated(b) - updated(a)).slice(0, MAX_CHATS),
  };
}

export default function Home() {
  const { t, i18n } = useTranslation();
  const { data, error, stale, reload } = useLoad(loadHome);

  if (!data) {
    return <Page title={t('nav.home')}>{error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />}</Page>;
  }
  const { status, jobs, unreadable, projects, chats } = data;
  const apps = (status.connected_platforms || []).filter(isChatApp);
  const degraded = byApp(status.degraded_platforms || []);

  return (
    <Page title={t('nav.home')} className="space-y-8">
      {stale && <StaleNotice onRetry={reload} />}
      <p className="text-ink-2">
        {t('home.running', {
          time: formatDuration(status.uptime_seconds, i18n.language),
          projects: t('home.projects', { count: projects.length }),
          apps: t('home.apps', { count: apps.length }),
        })}
      </p>

      {(jobs.failed.length > 0 || jobs.error !== undefined || degraded.length > 0 || unreadable.length > 0) && (
        <Section title={t('home.attention')}>
          {degraded.map(({ name, reason, since }) => (
            <Problem key={name} title={t('home.appProblem', { app: appName(name) })} hint={t('home.appProblemHint')} error={reason} time={since} />
          ))}
          {jobs.failed.map((job) => (
            <Problem
              key={job.id}
              title={t('home.jobFailed', { name: jobName(job) })}
              hint={t('cron.lastRunFailedHint')}
              error={job.last_error}
              project={job.project}
              time={job.last_run}
              action={<Link to={jobPath(job.id)} className={buttonClass('secondary', 'sm')}>{t('home.openSchedule')}</Link>}
            />
          ))}
          {jobs.error !== undefined && (
            <Problem title={t('home.jobsUnknown')} error={jobs.error} action={<Retry onClick={reload} />} />
          )}
          {unreadable.map(({ project, error: reason }) => (
            <Problem key={project} title={t('home.chatsUnknown', { project })} error={reason} action={<Retry onClick={reload} />} />
          ))}
        </Section>
      )}

      {projects.length === 0 ? (
        <div className="flex flex-col items-center py-12 text-center">
          <p className="font-medium">{t('home.noProjects')}</p>
          <p className="mt-1 max-w-sm text-ink-2">{t('home.noProjectsHint')}</p>
          <Link to="/projects" className={buttonClass('primary', 'md', 'mt-4')}>{t('setup.addProject')}</Link>
        </div>
      ) : (
        <div className="grid gap-8 lg:grid-cols-[minmax(0,1.9fr)_minmax(0,1fr)] lg:gap-12">
          <Section title={t('home.recentChats')} more={<More to="/chats">{t('home.allChats')}</More>}>
            {chats.length === 0 && <li className="py-2 text-ink-2">{t('home.noChats')}</li>}
            {chats.map((chat) => <ChatRow key={`${chat.project}/${chat.id}`} chat={chat} />)}
          </Section>
          <Section title={t('nav.projects')} more={<More to="/projects">{t('home.allProjects')}</More>}>
            {projects.slice(0, MAX_PROJECTS).map((project) => <ProjectRow key={project.name} project={project} />)}
          </Section>
        </div>
      )}
    </Page>
  );
}

function Section({ title, more, children }: { title: string; more?: ReactNode; children: ReactNode }) {
  return (
    <section className="min-w-0">
      <div className="mb-1 flex h-7 items-center justify-between gap-3">
        <h2 className="text-ui font-semibold">{title}</h2>
        {more}
      </div>
      <ul className="divide-y divide-line">{children}</ul>
    </section>
  );
}

// On a phone it can be tapped in an area of 44px around the text.
const moreClass = 'relative rounded text-ui text-ink-2 after:absolute after:-inset-x-2 after:-inset-y-3.5 hover:text-ink hover:underline md:after:hidden';

function More({ to, children }: { to: string; children: ReactNode }) {
  return <Link to={to} className={moreClass}>{children}</Link>;
}

function Retry({ onClick }: { onClick: () => void }) {
  const { t } = useTranslation();
  return <Button variant="secondary" size="sm" onClick={onClick}>{t('setup.retry')}</Button>;
}

interface ProblemProps {
  title: string;
  hint?: string;
  error?: unknown;
  project?: string;
  time?: string;
  action?: ReactNode;
}

function Problem({ title, hint, error, project, time, action }: ProblemProps) {
  const { i18n } = useTranslation();
  return (
    <li className="flex flex-wrap items-start gap-x-3 gap-y-1 py-2.5">
      <WarningCircleIcon size={18} className="mt-px shrink-0 text-bad" />
      <div className="min-w-0 flex-1">
        <p className="break-words font-medium">{title}</p>
        {hint && <p className="text-ui text-ink-2">{hint}</p>}
        <ErrorDetails error={error} />
      </div>
      {project && <span className="hidden w-24 truncate text-ui leading-7 text-ink-2 md:block">{project}</span>}
      {time && <Time value={time} locale={i18n.language} className="hidden leading-7 md:block" />}
      {/* On a phone, on its own line under the text. */}
      {action && <div className="max-md:w-full max-md:pl-[30px]">{action}</div>}
    </li>
  );
}

function Time({ value, locale, className = '' }: { value: string; locale: string; className?: string }) {
  return <time dateTime={value} className={`min-w-16 shrink-0 text-right text-ui text-ink-3 ${className}`}>{shortTime(value, locale)}</time>;
}

const rowClass = '-mx-2 flex min-h-14 items-center gap-3 rounded-md px-2 py-2 transition-colors duration-100 hover:bg-hover active:bg-press';

function ChatRow({ chat }: { chat: Session & { project: string } }) {
  const { t, i18n } = useTranslation();
  return (
    <li>
      <Link to={chatPath(chat.project, chat.id)} className={rowClass}>
        <span className="min-w-0 flex-1">
          <span className="block truncate font-medium">{chatTitle(chat)}</span>
          <span className="block truncate text-ui text-ink-2">
            {chat.last_message?.content ? messagePreview(chat.last_message.content) : t('chat.noMessages')}
          </span>
        </span>
        <span className="hidden w-24 truncate text-ui text-ink-2 md:block">{chat.project}</span>
        <span className="hidden w-20 truncate text-ui text-ink-2 md:block">{appName(chat.platform)}</span>
        <Time value={chat.updated_at || chat.created_at} locale={i18n.language} />
      </Link>
    </li>
  );
}

function ProjectRow({ project }: { project: ProjectSummary }) {
  const { t } = useTranslation();
  const agent = agentName(project.agent_type);
  const apps = (project.platforms || []).filter(isChatApp).map(appName).join(', ');
  return (
    <li>
      <Link to={projectPath(project.name)} className={rowClass}>
        <span className="min-w-0 flex-1">
          <span className="block truncate font-medium">{project.name}</span>
          <span className="block truncate text-ui text-ink-2">{apps ? t('home.agentOnApps', { agent, apps }) : agent}</span>
        </span>
        <span className="shrink-0 text-ui text-ink-3">{t('home.chats', { count: project.sessions_count })}</span>
      </Link>
    </li>
  );
}
