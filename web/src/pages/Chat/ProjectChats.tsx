import { useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import ChatRow, { newestFirst } from '@/components/ChatRow';
import { EmptyState, List, LoadError, Loading, Modal } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { listSessions } from '@/api/sessions';

/** The other chats of the project, over an open one. */
export default function ProjectChats({ project, onClose }: { project: string; onClose: () => void }) {
  const { t } = useTranslation();
  const load = useCallback(async (signal: AbortSignal) => {
    const { sessions } = await listSessions(project, signal);
    return (sessions || []).map((session) => ({ ...session, project })).sort(newestFirst);
  }, [project]);
  const { data: chats, error, reload } = useLoad(load);

  return (
    <Modal open onClose={onClose} title={t('chat.sessions')}>
      {!chats && (error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />)}
      {chats?.length === 0 && <EmptyState title={t('cron.noChats')} />}
      {chats && chats.length > 0 && <List>{chats.map((chat) => <ChatRow key={chat.id} chat={chat} />)}</List>}
    </Modal>
  );
}
