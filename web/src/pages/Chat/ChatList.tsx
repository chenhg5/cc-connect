import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useNavigate, useSearchParams } from 'react-router-dom';
import ChatRow, { newestFirst } from '@/components/ChatRow';
import Page from '@/components/Layout/Page';
import Problem from '@/components/Problem';
import { Button, EmptyState, List, LoadError, Loading, Modal, Row, Select, StaleNotice } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { listProjects } from '@/api/projects';
import { listSessions } from '@/api/sessions';
import { agentName } from '@/lib/names';
import { chatPath } from '@/lib/paths';

const PAGE = 50;

async function loadChats(signal: AbortSignal) {
  const { projects } = await listProjects(signal);
  const sorted = (projects || []).sort((a, b) => a.name.localeCompare(b.name));
  const unreadable: { project: string; error: unknown }[] = [];
  const chats = await Promise.all(sorted.map(async ({ name }) => {
    try {
      const { sessions } = await listSessions(name, signal);
      return (sessions || []).map((session) => ({ ...session, project: name }));
    } catch (error) {
      unreadable.push({ project: name, error });
      return [];
    }
  }));
  return { projects: sorted, unreadable, chats: chats.flat().sort(newestFirst) };
}

/** The chats of all projects, the newest first. */
export default function ChatList() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const { data, error, stale, reload } = useLoad(loadChats);
  const [params, setParams] = useSearchParams();
  const project = params.get('project') ?? '';
  const [shown, setShown] = useState(PAGE);
  const [choosing, setChoosing] = useState(false);

  const projects = data?.projects ?? [];
  const start = (name: string) => navigate(chatPath(name), { state: { startNew: true } });
  const add = (
    <Button disabled={projects.length === 0} onClick={() => { if (projects.length === 1) start(projects[0].name); else setChoosing(true); }}>
      {t('chat.newChat')}
    </Button>
  );
  const chats = (data?.chats ?? []).filter((chat) => !project || chat.project === project);

  return (
    <Page title={t('nav.chats')} subtitle={t('nav.about.chats')} actions={add}>
      {!data ? (
        error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />
      ) : (
        <>
          {stale && <StaleNotice onRetry={reload} />}
          {data.unreadable.length > 0 && (
            <List>
              {data.unreadable.map((failed) => (
                <Problem
                  key={failed.project}
                  title={t('home.chatsUnknown', { project: failed.project })}
                  error={failed.error}
                  action={<Button variant="secondary" size="sm" onClick={reload}>{t('setup.retry')}</Button>}
                />
              ))}
            </List>
          )}
          <div className="space-y-3">
            {projects.length > 1 && (
              <div className="md:w-56">
                <Select
                  aria-label={t('cron.project')}
                  value={project}
                  onChange={(name) => { setParams(name ? { project: name } : {}, { replace: true }); setShown(PAGE); }}
                  options={[{ value: '', label: t('sessions.allProjects') }, ...projects.map(({ name }) => ({ value: name, label: name }))]}
                />
              </div>
            )}
            {chats.length === 0
              ? <EmptyState title={t(projects.length === 0 ? 'home.noProjects' : 'cron.noChats')} hint={t(projects.length === 0 ? 'home.noProjectsHint' : 'home.noChats')} />
              : <List>{chats.slice(0, shown).map((chat) => <ChatRow key={`${chat.project}/${chat.id}`} chat={chat} showProject={!project} />)}</List>}
            {chats.length > shown && (
              <div className="flex justify-center">
                <Button variant="secondary" size="sm" onClick={() => setShown(shown + PAGE)}>{t('common.showMore')}</Button>
              </div>
            )}
          </div>
        </>
      )}
      <Modal open={choosing} onClose={() => setChoosing(false)} title={t('chat.newChatIn')}>
        <List>
          {projects.map(({ name, agent_type: agent }) => <Row key={name} title={name} detail={agentName(agent)} onClick={() => start(name)} />)}
        </List>
      </Modal>
    </Page>
  );
}
