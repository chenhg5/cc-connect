import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import { ArrowRightIcon, ChatCircleIcon, RobotIcon, UserIcon } from '@phosphor-icons/react';
import { Card, EmptyState, Badge, LoadError, Loading, StaleNotice } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { listProjects, type ProjectSummary } from '@/api/projects';
import { listSessions, type Session } from '@/api/sessions';

interface ChatEntry {
  project: ProjectSummary;
  latestSession: Session | null;
}

function timeAgo(iso: string, t: (k: string) => string): string {
  if (!iso) return '';
  const diff = Date.now() - new Date(iso).getTime();
  const mins = Math.floor(diff / 60000);
  if (mins < 1) return t('sessions.justNow');
  if (mins < 60) return `${mins}m`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h`;
  return `${Math.floor(hours / 24)}d`;
}

const lastActive = (session: Session | null) => session?.updated_at || session?.created_at || '';

async function loadChats(signal: AbortSignal): Promise<ChatEntry[]> {
  const { projects } = await listProjects(signal);
  const entries = await Promise.all((projects || []).map(async (project) => {
    try {
      const { sessions } = await listSessions(project.name, signal);
      const sorted = (sessions || []).sort((a, b) => lastActive(b).localeCompare(lastActive(a)));
      return { project, latestSession: sorted[0] || null };
    } catch {
      return { project, latestSession: null };
    }
  }));
  return entries.sort((a, b) => lastActive(b.latestSession).localeCompare(lastActive(a.latestSession)));
}

export default function ChatList() {
  const { t } = useTranslation();
  const { data: entries, error, stale, reload } = useLoad(loadChats);

  if (!entries && error === undefined) return <Loading />;

  return (
    <div className="animate-fade-in space-y-4 ">
      <h2 className="text-lg font-bold text-gray-900 dark:text-white">{t('nav.chat')}</h2>
      {stale && <StaleNotice onRetry={reload} />}

      {!entries ? (
        <LoadError error={error} onRetry={reload} />
      ) : entries.length === 0 ? (
        <EmptyState message={t('chat.noChats')} icon={ChatCircleIcon} />
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {entries.map(({ project, latestSession }) => {
            const hasLive = latestSession?.live;
            const lastMsg = latestSession?.last_message;
            const ts = lastActive(latestSession);

            return (
              <Link key={project.name} to={`/chat/${project.name}`}>
                <Card hover className="h-full flex flex-col">
                  <div className="flex items-start justify-between mb-3">
                    <div className="flex items-center gap-2">
                      <ChatCircleIcon size={18} className="text-accent" />
                      <h3 className="font-semibold text-gray-900 dark:text-white">{project.name}</h3>
                      {hasLive && <span className="h-1.5 w-1.5 shrink-0 rounded-full bg-current" />}
                    </div>
                    <ArrowRightIcon size={16} className="text-ink-3" />
                  </div>

                  <div className="flex-1 min-h-[2rem] mb-3">
                    {lastMsg ? (
                      <p className="text-xs text-gray-500 dark:text-gray-400 line-clamp-2 leading-relaxed">
                        {lastMsg.role === 'user' ? (
                          <UserIcon size={16} className="inline mr-1 -mt-0.5 opacity-60" />
                        ) : (
                          <RobotIcon size={16} className="inline mr-1 -mt-0.5 opacity-60" />
                        )}
                        {lastMsg.content.replace(/\n/g, ' ').slice(0, 120)}
                      </p>
                    ) : (
                      <p className="text-xs text-gray-400 dark:text-gray-500 italic">
                        {t('chat.noMessages')}
                      </p>
                    )}
                  </div>

                  <div className="flex items-center justify-between text-xs text-gray-500 dark:text-gray-400 mt-auto pt-3 border-t border-gray-100 dark:border-gray-800">
                    <div className="flex items-center gap-1.5">
                      <Badge className="text-xs">{project.agent_type}</Badge>
                      {project.platforms?.slice(0, 2).map((pl) => <Badge key={pl}>{pl}</Badge>)}
                      {(project.platforms?.length ?? 0) > 2 && (
                        <Badge>+{project.platforms!.length - 2}</Badge>
                      )}
                    </div>
                    <div className="flex items-center gap-2">
                      <span>{project.sessions_count} {t('chat.sessions', 'sessions')}</span>
                      {ts && <span className="text-gray-400">{timeAgo(ts, t)}</span>}
                    </div>
                  </div>
                </Card>
              </Link>
            );
          })}
        </div>
      )}
    </div>
  );
}
