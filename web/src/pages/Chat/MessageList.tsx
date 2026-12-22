import { useEffect, useImperativeHandle, useRef, useState, type Ref } from 'react';
import { useTranslation } from 'react-i18next';
import { ArrowDownIcon, ChatCircleIcon } from '@phosphor-icons/react';
import { TypingBubble } from '@/components/ui';
import { messageTime } from '@/lib/shortTime';
import { cn } from '@/lib/utils';
import AgentContent from './AgentCard';
import { CopyButton } from './Markdown';
import { startsNewTime, type ChatMessage } from './messages';

interface MessageListProps {
  messages: ChatMessage[];
  typing: boolean;
  /** Who answers, for screen readers. */
  agent: string;
  onAction: (value: string) => void;
  ref?: Ref<{ toEnd: () => void }>;
}

/** The conversation. It follows new text at the end, unless someone has scrolled up to read. */
export default function MessageList({ messages, typing, agent, onAction, ref }: MessageListProps) {
  const { t, i18n } = useTranslation();
  const scroller = useRef<HTMLDivElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const following = useRef(true);
  const lastTop = useRef(0);
  const [away, setAway] = useState(false);
  const streaming = messages.some((m) => m.streaming);

  const toEnd = () => {
    following.current = true;
    const el = scroller.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
    lastTop.current = el.scrollTop;
    setAway(false);
  };
  useImperativeHandle(ref, () => ({ toEnd }), []);

  useEffect(() => {
    if (!scroller.current || !content.current) return;
    const observer = new ResizeObserver(() => { if (following.current) toEnd(); });
    observer.observe(scroller.current);
    observer.observe(content.current);
    return () => observer.disconnect();
  }, []);

  const onScroll = () => {
    const el = scroller.current;
    if (!el) return;
    const atEnd = el.scrollHeight - el.scrollTop - el.clientHeight < 48;
    // Being away from the end isn't enough: text may have come in since the last jump there.
    following.current = atEnd || (following.current && el.scrollTop >= lastTop.current);
    lastTop.current = el.scrollTop;
    setAway(!following.current);
  };

  return (
    <div className="relative -mx-4 min-h-0 flex-1 md:-mx-8">
      <div
        ref={scroller}
        onScroll={onScroll}
        role="log"
        aria-label={t('chat.messages')}
        aria-busy={streaming || undefined}
        tabIndex={0}
        className="h-full overflow-y-auto overscroll-contain px-4 -outline-offset-2 md:px-8"
      >
        <div ref={content} className="mx-auto flex min-h-full max-w-[720px] flex-col gap-5 py-6">
          {messages.length === 0 && !typing && (
            <div className="m-auto flex flex-col items-center text-center">
              <ChatCircleIcon size={22} className="mb-3 text-ink-3" />
              <p className="font-medium text-ink">{t('chat.emptyHint')}</p>
              <p className="mt-1 text-ink-2">{t('chat.slashHint')}</p>
            </div>
          )}
          {messages.map((message, i) => (
            <div key={message.id} className="flex flex-col gap-5">
              {startsNewTime(messages[i - 1], message) && (
                <p className="text-center text-xs text-ink-3">{messageTime(message.timestamp, i18n.language)}</p>
              )}
              {message.role === 'user' ? <Own message={message} /> : <Answer message={message} agent={agent} onAction={onAction} />}
            </div>
          ))}
          {typing && !streaming && <div role="status" aria-label={t('chat.working', { agent })}><TypingBubble /></div>}
        </div>
      </div>
      {away && (
        <button
          type="button"
          onClick={toEnd}
          aria-label={t('chat.toEnd')}
          className="animate-fade-in absolute bottom-3 left-1/2 -ml-[22px] flex h-11 w-11 items-center justify-center rounded-full bg-menu text-ink-2 shadow-pop hover:text-ink md:-ml-4 md:h-8 md:w-8"
        >
          <ArrowDownIcon size={18} />
        </button>
      )}
    </div>
  );
}

function Own({ message }: { message: ChatMessage }) {
  const { t } = useTranslation();
  return (
    <div className="ml-auto max-w-[85%] whitespace-pre-wrap break-words rounded-[18px] rounded-br-[6px] bg-gray-100 px-4 py-2.5 text-base text-ink dark:bg-control md:text-sm">
      <span className="sr-only">{t('chat.you')}: </span>
      {message.content || t('chat.unsupportedMessage')}
    </div>
  );
}

function Answer({ message, agent, onAction }: { message: ChatMessage; agent: string; onAction: (value: string) => void }) {
  const { t } = useTranslation();
  const empty = !message.content && !message.card && !message.buttons && !message.streaming;
  return (
    <div className="group/answer min-w-0">
      <span className="sr-only">{agent}: </span>
      {empty ? <p className="text-ink-3">{t('chat.unsupportedMessage')}</p> : <AgentContent message={message} onAction={onAction} />}
      {message.streaming && <span aria-hidden="true" className="caret" />}
      {message.content && !message.streaming && !message.buttons && (
        <CopyButton
          text={message.content}
          className={cn(
            '-mb-3 -ml-3 mt-0 md:-mb-4 md:-ml-1.5 md:mt-1',
            'transition-opacity [@media(hover:hover)]:opacity-0 [@media(hover:hover)]:focus-visible:opacity-100 group-hover/answer:!opacity-100',
          )}
        />
      )}
    </div>
  );
}
