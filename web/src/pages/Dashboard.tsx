import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import {
  CaretRightIcon,
  ChatCircleIcon,
  ClockIcon,
  FolderIcon,
  StackIcon,
} from '@phosphor-icons/react';
import Page from '@/components/Layout/Page';
import { chatPath } from '@/lib/paths';
import { StatCard, Badge, EmptyState, LoadError, Loading, StaleNotice } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { getStatus } from '@/api/status';
import { listProjects } from '@/api/projects';
import { listSessions } from '@/api/sessions';
import { formatUptime, formatTime } from '@/lib/utils';

const MAX_ITEMS = 4;

async function loadDashboard(signal: AbortSignal) {
  const [status, { projects }] = await Promise.all([getStatus(signal), listProjects(signal)]);
  const lists = await Promise.allSettled((projects || []).map(async ({ name }) => (
    ((await listSessions(name, signal)).sessions || []).map((session) => ({ ...session, project: name }))
  )));
  const recentSessions = lists
    .flatMap((list) => (list.status === 'fulfilled' ? list.value : []))
    .sort((a, b) => new Date(b.updated_at).getTime() - new Date(a.updated_at).getTime())
    .slice(0, MAX_ITEMS);
  return { status, projects: projects || [], recentSessions };
}

export default function Dashboard() {
  const { t } = useTranslation();
  const { data, error, stale, reload } = useLoad(loadDashboard);

  if (!data) {
    return <Page title={t('nav.home')}>{error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />}</Page>;
  }
  const { status, projects, recentSessions } = data;

  return (
    <Page title={t('nav.home')} className="space-y-8">
      {stale && <StaleNotice onRetry={reload} />}
      {/* Stats */}
      <div className="grid grid-cols-2 lg:grid-cols-4 gap-3">
        <StatCard label={t('dashboard.version')} value={status?.version || '-'} />
        <StatCard label={t('dashboard.uptime')} value={status ? formatUptime(status.uptime_seconds) : '-'} />
        <StatCard label={t('dashboard.platforms')} value={status?.connected_platforms?.length ?? 0} />
        <StatCard label={t('dashboard.projects')} value={status?.projects_count ?? 0} />
      </div>

      {/* Projects */}
      <section>
        <div className="flex items-center justify-between mb-3">
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white flex items-center gap-1.5">
            <FolderIcon size={16} className="text-gray-400" />
            {t('nav.projects')}
          </h3>
          <Link to="/projects" className="text-xs text-accent hover:underline flex items-center gap-0.5">
            {t('common.viewAll')} <CaretRightIcon size={16} />
          </Link>
        </div>
        {projects.length === 0 ? (
          <div className="rounded-xl border border-gray-200/80 dark:border-white/[0.06] bg-white dark:bg-white/[0.02] p-8">
            <EmptyState message={t('projects.noProjects')} icon={StackIcon} />
          </div>
        ) : (
          <div className="grid grid-cols-2 md:grid-cols-3 xl:grid-cols-4 gap-3">
            {projects.slice(0, MAX_ITEMS).map((p) => (
              <Link
                key={p.name}
                to={chatPath(p.name)}
                className="block p-4 rounded-xl border border-gray-200/80 dark:border-white/[0.06] bg-white dark:bg-white/[0.02] hover:border-accent/40 hover:shadow-md hover:shadow-accent/5 transition-all"
              >
                <div className="flex items-center gap-2.5 mb-3">
                  <div className="w-8 h-8 rounded-lg bg-accent/10 flex items-center justify-center shrink-0">
                    <FolderIcon size={16} className="text-accent" />
                  </div>
                  <div className="min-w-0 flex-1">
                    <p className="text-sm font-semibold text-gray-900 dark:text-white truncate">{p.name}</p>
                    <p className="text-xs text-gray-400 font-mono">{p.agent_type}</p>
                  </div>
                </div>
                <div className="flex flex-wrap gap-1 mb-2">
                  {p.platforms?.slice(0, 3).map((pl) => (
                    <Badge key={pl} className="text-xs">{pl}</Badge>
                  ))}
                  {(p.platforms?.length ?? 0) > 3 && (
                    <Badge className="text-xs">+{p.platforms!.length - 3}</Badge>
                  )}
                </div>
                <p className="text-xs text-gray-400">{p.sessions_count} sessions</p>
              </Link>
            ))}
          </div>
        )}
      </section>

      {/* Recent Sessions */}
      <section>
        <div className="flex items-center justify-between mb-3">
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white flex items-center gap-1.5">
            <ChatCircleIcon size={16} className="text-gray-400" />
            {t('dashboard.recentSessions')}
          </h3>
          <Link to="/chats" className="text-xs text-accent hover:underline flex items-center gap-0.5">
            {t('common.viewAll')} <CaretRightIcon size={16} />
          </Link>
        </div>
        {recentSessions.length === 0 ? (
          <div className="rounded-xl border border-gray-200/80 dark:border-white/[0.06] bg-white dark:bg-white/[0.02] p-8">
            <p className="text-xs text-gray-400 text-center">{t('sessions.noSessions')}</p>
          </div>
        ) : (
          <div className="grid grid-cols-2 md:grid-cols-3 xl:grid-cols-4 gap-3">
            {recentSessions.map((sess) => (
              <Link
                key={`${sess.project}-${sess.id}`}
                to={chatPath(sess.project, sess.id)}
                className="block p-4 rounded-xl border border-gray-200/80 dark:border-white/[0.06] bg-white dark:bg-white/[0.02] hover:border-accent/40 hover:shadow-md hover:shadow-accent/5 transition-all"
              >
                <div className="flex items-center gap-2.5 mb-3">
                  <div className={`w-2 h-2 rounded-full shrink-0 ${sess.active ? 'bg-green-400' : 'bg-gray-300 dark:bg-gray-600'}`} />
                  <p className="text-sm font-medium text-gray-900 dark:text-white truncate">
                    {sess.name || sess.id}
                  </p>
                </div>
                <Badge className="text-xs mb-2">{sess.project}</Badge>
                {sess.last_message && (
                  <p className="text-xs text-gray-400 truncate mb-2">
                    {sess.last_message.content.slice(0, 60)}
                  </p>
                )}
                <div className="flex items-center gap-1 text-xs text-gray-400">
                  <ClockIcon size={16} />
                  {formatTime(sess.updated_at)}
                </div>
              </Link>
            ))}
          </div>
        )}
      </section>
    </Page>
  );
}
