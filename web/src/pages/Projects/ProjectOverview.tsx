import { useCallback, useState } from 'react';
import { useTranslation } from 'react-i18next';
import ChatRow, { newestFirst } from '@/components/ChatRow';
import { Button, EmptyState, List, LoadError, Loading, Modal, More, Row, Section, Status } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import type { ProjectDetail } from '@/api/projects';
import { listSessions } from '@/api/sessions';
import { appName, isChatApp } from '@/lib/names';
import AddPlatform from './AddPlatform';
import type { Restart } from './ProjectDetail';

const MAX_CHATS = 5;

/** The chat apps of a project and its newest chats. */
export default function ProjectOverview({ project, onRestart }: { project: ProjectDetail; onRestart: (reason: Restart) => void }) {
  const { t } = useTranslation();
  const { name } = project;
  const [adding, setAdding] = useState(false);
  const load = useCallback(async (signal: AbortSignal) => {
    const { sessions } = await listSessions(name, signal);
    return (sessions || []).map((session) => ({ ...session, project: name })).sort(newestFirst);
  }, [name]);
  const { data: chats, error, reload } = useLoad(load);
  const apps = (project.platforms || []).filter(({ type }) => isChatApp(type));

  return (
    <>
      <Section title={t('projects.chatApps')} actions={<Button variant="secondary" size="sm" onClick={() => setAdding(true)}>{t('setup.addPlatform')}</Button>}>
        {apps.length === 0 ? <EmptyState title={t('projects.noApps')} hint={t('projects.noAppsHint')} /> : (
          <List>
            {apps.map(({ type, connected }) => (
              <Row key={type} dense title={appName(type)} meta={<Status tone={connected ? 'ok' : 'bad'}>{t(connected ? 'projects.connected' : 'projects.disconnected')}</Status>} />
            ))}
          </List>
        )}
      </Section>
      <Section title={t('home.recentChats')} actions={<More to={`/chats?project=${encodeURIComponent(name)}`}>{t('home.allChats')}</More>}>
        {!chats ? (
          error === undefined ? <Loading rows={3} /> : <LoadError error={error} onRetry={reload} />
        ) : chats.length === 0 ? (
          <EmptyState title={t('cron.noChats')} hint={t('cron.noChatsHint')} />
        ) : (
          <List>{chats.slice(0, MAX_CHATS).map((chat) => <ChatRow key={chat.id} chat={chat} />)}</List>
        )}
      </Section>
      <Modal open={adding} onClose={() => setAdding(false)} title={t('setup.addPlatform')}>
        <AddPlatform
          project={name}
          onSaved={(how) => {
            setAdding(false);
            onRestart(how === 'scanned' ? 'scanned' : 'platform');
          }}
        />
      </Modal>
    </>
  );
}
