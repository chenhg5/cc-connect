import { useEffect, useId, useLayoutEffect, useRef, useState, type KeyboardEvent } from 'react';
import { useTranslation } from 'react-i18next';
import { ArrowUpIcon, TerminalWindowIcon } from '@phosphor-icons/react';
import { isComposing } from '@/lib/ime';
import { moveHighlight } from '@/lib/listbox';
import { cn } from '@/lib/utils';
import { commandQuery, findCommands, type CommandGroup } from './commands';

const groupKeys: Record<CommandGroup, string> = {
  session: 'cmd.groupSession', settings: 'cmd.groupSettings', info: 'cmd.groupInfo', advanced: 'cmd.groupAdvanced',
};
const MAX_HEIGHT = 200;
const buttonClass = 'flex h-11 w-11 shrink-0 items-center justify-center rounded-md transition-colors duration-100 md:h-8 md:w-8';

interface ComposerProps {
  /** Whom the message is for. */
  to: string;
  /** Off while there is no connection. Typing still works. */
  connected: boolean;
  /** The agent is at work, and can be stopped. */
  working: boolean;
  onSend: (text: string) => void;
}

/** The message box. A slash at the start, or the button, brings up the commands. */
export default function Composer({ to, connected, working, onSend }: ComposerProps) {
  const { t } = useTranslation();
  const listId = useId();
  const root = useRef<HTMLDivElement>(null);
  const field = useRef<HTMLTextAreaElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const [text, setText] = useState('');
  // The commands show while one is typed, unless they were closed, or when the button asks for all of them.
  const [shown, setShown] = useState<'typed' | 'all' | 'closed'>('typed');
  const [active, setActive] = useState(0);

  const query = shown === 'all' ? '' : commandQuery(text);
  const found = connected && shown !== 'closed' && query !== null ? findCommands(query, t) : [];
  const open = found.length > 0;
  const optionId = (i: number) => `${listId}-${i}`;

  useLayoutEffect(() => {
    const el = field.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, MAX_HEIGHT)}px`;
  }, [text]);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: PointerEvent) => { if (!root.current?.contains(e.target as Node)) setShown('closed'); };
    document.addEventListener('pointerdown', onPointerDown);
    return () => document.removeEventListener('pointerdown', onPointerDown);
  }, [open]);

  useEffect(() => {
    if (open) list.current?.querySelector('[aria-selected=true]')?.scrollIntoView({ block: 'nearest' });
  }, [open, active]);

  const type = (value: string) => {
    setText(value);
    setShown('typed');
    setActive(0);
  };

  const submit = () => {
    if (!text.trim() || !connected) return;
    onSend(text.trim());
    type('');
  };

  const run = (cmd: string) => {
    // A message that was already written stays.
    if (shown === 'all') setShown('typed');
    else type('');
    onSend(cmd);
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (isComposing(e)) return;
    if (open) {
      const next = ['Home', 'End'].includes(e.key) ? null : moveHighlight(e.key, active, found.length);
      if (next !== null) {
        e.preventDefault();
        setActive(next);
        return;
      }
      if (e.key === 'Escape') {
        e.preventDefault();
        setShown('closed');
        return;
      }
      if (e.key === 'Enter' && !e.shiftKey) {
        e.preventDefault();
        run(found[active].cmd);
        return;
      }
    }
    // On a touch keyboard Enter starts a new line, because there is no Shift+Enter.
    if (e.key === 'Enter' && !e.shiftKey && !matchMedia('(pointer: coarse)').matches) {
      e.preventDefault();
      submit();
    }
  };

  const toggle = () => {
    setActive(0);
    setShown(open ? 'closed' : 'all');
    if (!matchMedia('(pointer: coarse)').matches) field.current?.focus();
  };

  return (
    <div ref={root} onBlur={(e) => { if (e.relatedTarget && !root.current?.contains(e.relatedTarget)) setShown('closed'); }} className="relative mx-auto w-full max-w-[720px]">
      {open && (
        <div
          ref={list}
          id={listId}
          role="listbox"
          aria-label={t('chat.commands')}
          // Keeps the focus in the text.
          onMouseDown={(e) => e.preventDefault()}
          className="animate-fade-in absolute inset-x-0 bottom-full z-10 mb-2 max-h-[min(360px,45dvh)] overflow-y-auto overscroll-contain rounded-lg bg-menu p-1 shadow-pop md:right-auto md:w-96"
        >
          {found.map((command, i) => (
            <div key={command.cmd} role="presentation">
              {query === '' && command.group !== found[i - 1]?.group && (
                <p role="presentation" className="px-3 pb-1 pt-2 text-xs text-ink-3 md:px-2">{t(groupKeys[command.group])}</p>
              )}
              <div
                id={optionId(i)}
                role="option"
                aria-selected={i === active}
                onMouseMove={(e) => { if (e.movementX || e.movementY) setActive(i); }}
                onClick={() => run(command.cmd)}
                className={cn('flex h-11 cursor-default items-center gap-3 rounded-md px-3 text-base md:h-8 md:px-2 md:text-ui', i === active && 'bg-selected')}
              >
                <span className="min-w-0 flex-1 truncate">{t(command.labelKey)}</span>
                <span className="shrink-0 font-mono text-ui text-ink-3 md:text-xs">{command.cmd}</span>
              </div>
            </div>
          ))}
        </div>
      )}
      <div className="flex items-end gap-1 rounded-lg border border-control-line bg-control p-1 focus-within:border-tint focus-within:outline focus-within:outline-2 focus-within:outline-tint/35 hover:border-ink-3 focus-within:hover:border-tint">
        <button
          type="button"
          onMouseDown={(e) => e.preventDefault()}
          onClick={toggle}
          disabled={!connected}
          aria-label={t('chat.commands')}
          aria-expanded={open}
          className={cn(buttonClass, 'text-ink-2 hover:bg-hover hover:text-ink active:bg-press disabled:opacity-45', open && 'bg-press text-ink')}
        >
          <TerminalWindowIcon size={18} />
        </button>
        <textarea
          ref={field}
          rows={1}
          value={text}
          onChange={(e) => type(e.target.value)}
          onKeyDown={onKeyDown}
          placeholder={t('chat.messageTo', { name: to })}
          aria-label={t('sessions.messageInput')}
          aria-autocomplete="list"
          aria-controls={open ? listId : undefined}
          aria-activedescendant={open ? optionId(active) : undefined}
          className="block min-w-0 flex-1 resize-none bg-transparent px-1 py-2.5 text-base text-ink outline-none placeholder:text-ink-3 md:py-1.5 md:text-sm"
        />
        {working && !text.trim() ? (
          <button
            type="button"
            onClick={() => onSend('/stop')}
            disabled={!connected}
            aria-label={t('chat.stop')}
            className={cn(buttonClass, 'bg-accent text-accent-on hover:bg-accent-dim active:bg-accent-press')}
          >
            <span className="h-3 w-3 rounded-[3px] bg-current" />
          </button>
        ) : (
          <button
            type="button"
            onClick={submit}
            disabled={!connected || !text.trim()}
            aria-label={t('sessions.send')}
            className={cn(buttonClass, 'bg-accent text-accent-on hover:bg-accent-dim active:bg-accent-press disabled:opacity-45')}
          >
            <ArrowUpIcon size={18} />
          </button>
        )}
      </div>
    </div>
  );
}
