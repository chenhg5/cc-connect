import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useLocation, useNavigate, useParams } from 'react-router-dom';
import { ListBulletsIcon, NotePencilIcon } from '@phosphor-icons/react';
import Page, { columnClass } from '@/components/Layout/Page';
import { ErrorNotice, IconButton, LoadError, Loading, StaleNotice, boxClass } from '@/components/ui';
import type { BridgeConfigResult } from '@/hooks/useBridgeSocket';
import { chatTitle } from '@/lib/chatText';
import { agentName, appName } from '@/lib/names';
import { chatPath } from '@/lib/paths';
import { cn } from '@/lib/utils';
import { sessionOwnerLabel } from '@/pages/Sessions/sessionIdentity';
import CommandDialog from './CommandDialog';
import Composer from './Composer';
import MessageList from './MessageList';
import ProjectChats from './ProjectChats';
import { useConversation } from './useConversation';

/** One conversation. Without a session in the address it is the project's chat in this web UI. */
export default function ChatView() {
  const { t } = useTranslation();
  const { name: project = '', session: sessionId } = useParams();
  const navigate = useNavigate();
  const location = useLocation();
  const chat = useConversation(project, sessionId);
  const { session, connected, send, clear } = chat;
  const list = useRef<{ toEnd: () => void }>(null);

  const [listOpen, setListOpen] = useState(false);
  // Closes with any step to a chat: a click, also on the one that is open, or Back and Forward.
  useEffect(() => setListOpen(false), [location.key]);

  // A new chat starts in the web chat, once that is open and connected.
  const startNew = !sessionId && location.state?.startNew === true;
  useEffect(() => {
    if (!startNew || !connected || !chat.loaded) return;
    navigate(chatPath(project), { replace: true, state: null });
    clear();
    send('/new');
  }, [startNew, connected, chat.loaded]); // eslint-disable-line react-hooks/exhaustive-deps

  const newChat = () => {
    navigate(chatPath(project), { state: { startNew: true }, replace: !sessionId });
  };

  const submit = (text: string) => {
    list.current?.toEnd();
    send(text);
  };

  const picked = sessionId ? session : null;
  const title = sessionId ? (picked ? chatTitle(picked, t('chat.untitled')) : project) : t('chat.web');
  const owner = picked && sessionOwnerLabel(picked);
  const subtitle = [project, picked?.platform && appName(picked.platform), owner !== title && owner].filter(Boolean).join(', ');
  const agent = session?.agent_type ? agentName(session.agent_type) : t('chat.agent');

  return (
    <Page
      title={title}
      subtitle={subtitle === title ? undefined : subtitle}
      back="/chats"
      fill
      actions={(
        <>
          <IconButton label={t('chat.sessions')} onClick={() => setListOpen(true)}><ListBulletsIcon size={18} /></IconButton>
          <IconButton label={t('chat.newChat')} disabled={!connected} onClick={newChat}><NotePencilIcon size={18} /></IconButton>
        </>
      )}
    >
      {!chat.loaded ? (
        <div className={cn(columnClass, 'py-6')}>{chat.error === undefined ? <Loading bare rows={4} /> : <LoadError error={chat.error} onRetry={chat.reload} />}</div>
      ) : (
        <>
          {chat.stale && <div className={cn(columnClass, 'shrink-0 pt-3')}><StaleNotice onRetry={chat.reload} /></div>}
          <MessageList ref={list} messages={chat.messages} typing={chat.typing} agent={agent} onAction={chat.act} />
          <div className={cn(columnClass, 'relative shrink-0 pb-[max(12px,env(safe-area-inset-bottom))] pt-1 md:pb-5')}>
            {chat.bridge?.unavailable ? (
              <Unavailable bridge={chat.bridge} />
            ) : (
              <>
                {chat.bridge && !connected && <Connection lost={chat.status === 'error' || chat.status === 'disconnected'} />}
                <Composer
                  key={sessionId}
                  to={project}
                  connected={connected}
                  working={chat.typing || chat.messages.some((m) => m.streaming)}
                  onSend={submit}
                />
              </>
            )}
          </div>
        </>
      )}
      {listOpen && <ProjectChats project={project} onClose={() => setListOpen(false)} />}
      <CommandDialog run={chat.run} onClose={chat.closeRun} onAction={chat.act} />
    </Page>
  );
}

/** Lies above the message box without moving it, and stays away when the connection is there at once. */
function Connection({ lost }: { lost: boolean }) {
  const { t } = useTranslation();
  // Every new try connects again; the text doesn't change for that.
  const failed = useRef(false);
  if (lost) failed.current = true;
  return (
    <div role="status" className="loading pointer-events-none absolute inset-x-0 bottom-full z-[1] flex justify-center pb-1">
      <span className="rounded-full bg-menu px-3 py-1 text-ui text-ink-2 shadow-pop">{t(failed.current ? 'chat.reconnecting' : 'chat.connecting')}</span>
    </div>
  );
}

function Unavailable({ bridge }: { bridge: BridgeConfigResult }) {
  const { t } = useTranslation();
  const key = { disabled: 'chat.off', 'start-failed': 'chat.failed', 'management-error': 'chat.unreachable' }[bridge.unavailable ?? 'disabled'];
  return (
    <div className={cn(boxClass, 'px-4 py-3')}>
      <ErrorNotice
        announce={false}
        title={t(`${key}Title`)}
        message={t(`${key}Hint`)}
        error={bridge.detail || undefined}
      />
    </div>
  );
}
