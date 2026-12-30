import { useTranslation } from 'react-i18next';
import { Row } from '@/components/ui';
import type { Session } from '@/api/sessions';
import { chatTitle, messagePreview } from '@/lib/chatText';
import { appName } from '@/lib/names';
import { chatPath } from '@/lib/paths';
import { shortTime } from '@/lib/shortTime';

export interface ProjectChat extends Session {
  project: string;
}

/** When a chat last changed. */
export const chatChanged = (chat: Session) => chat.updated_at || chat.created_at || '';
export const newestFirst = (a: Session, b: Session) => (new Date(chatChanged(b)).getTime() || 0) - (new Date(chatChanged(a)).getTime() || 0);

/** A chat in a list: what it is called, its last message, where it is and when it last changed. */
export default function ChatRow({ chat, showProject }: { chat: ProjectChat; showProject?: boolean }) {
  const { t, i18n } = useTranslation();
  return (
    <Row
      to={chatPath(chat.project, chat.id)}
      title={chatTitle(chat, t('chat.untitled'))}
      detail={chat.last_message?.content ? messagePreview(chat.last_message.content) : t('chat.noMessages')}
      meta={(
        <span className="flex gap-3">
          {showProject && <span className="hidden w-28 truncate text-left text-ink-2 md:block">{chat.project}</span>}
          <span className="hidden w-24 truncate text-left text-ink-2 lg:block">{appName(chat.platform)}</span>
          <time dateTime={chatChanged(chat)} className="min-w-20">{shortTime(chatChanged(chat), i18n.language)}</time>
        </span>
      )}
    />
  );
}
