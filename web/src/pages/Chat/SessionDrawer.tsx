import { useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ChatCircleIcon, MagnifyingGlassIcon, PlusIcon, RobotIcon, UserIcon, UsersIcon, XIcon,
} from '@phosphor-icons/react';
import { Badge } from '@/components/ui';
import type { Session } from '@/api/sessions';
import { sessionTitle } from '@/lib/session';
import { cn } from '@/lib/utils';

const WIDTH_STORAGE_KEY = 'cc.sessionDrawerWidth';
const DEFAULT_DRAWER_WIDTH = 420;
const MIN_DRAWER_WIDTH = 300;
const MAX_DRAWER_WIDTH = 760;

function clampWidth(width: number): number {
  const viewportMax = typeof window !== 'undefined' ? window.innerWidth - 48 : MAX_DRAWER_WIDTH;
  const max = Math.max(MIN_DRAWER_WIDTH, Math.min(MAX_DRAWER_WIDTH, viewportMax));
  return Math.min(max, Math.max(MIN_DRAWER_WIDTH, Math.round(width)));
}

function readStoredWidth(): number {
  try {
    const raw = typeof window !== 'undefined' ? window.localStorage.getItem(WIDTH_STORAGE_KEY) : null;
    const parsed = raw ? Number(raw) : NaN;
    return Number.isFinite(parsed) ? clampWidth(parsed) : DEFAULT_DRAWER_WIDTH;
  } catch {
    return DEFAULT_DRAWER_WIDTH;
  }
}

function timeAgo(iso: string): string {
  if (!iso) return '';
  const diff = Date.now() - new Date(iso).getTime();
  const mins = Math.floor(diff / 60000);
  if (mins < 1) return '<1m';
  if (mins < 60) return `${mins}m`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h`;
  return `${Math.floor(hours / 24)}d`;
}

interface Props {
  open: boolean;
  onClose: () => void;
  sessions: Session[];
  currentSessionId: string;
  onSelect: (session: Session) => void;
  onNewSession?: () => void;
}

export default function SessionDrawer({ open, onClose, sessions, currentSessionId, onSelect, onNewSession }: Props) {
  const { t } = useTranslation();
  const [width, setWidth] = useState<number>(readStoredWidth);
  const [resizing, setResizing] = useState(false);
  const [query, setQuery] = useState('');
  const [chatTypeFilter, setChatTypeFilter] = useState<'all' | 'group' | 'direct'>('all');
  const [platformFilter, setPlatformFilter] = useState('all');
  const resizeStateRef = useRef<{ startX: number; startWidth: number } | null>(null);

  // Lock text selection / cursor while dragging the resize handle.
  useEffect(() => {
    if (!resizing) return;
    const prevCursor = document.body.style.cursor;
    const prevSelect = document.body.style.userSelect;
    document.body.style.cursor = 'col-resize';
    document.body.style.userSelect = 'none';
    return () => {
      document.body.style.cursor = prevCursor;
      document.body.style.userSelect = prevSelect;
    };
  }, [resizing]);

  // Keep the drawer within the viewport when the window shrinks.
  useEffect(() => {
    const onResize = () => setWidth((w) => clampWidth(w));
    window.addEventListener('resize', onResize);
    return () => window.removeEventListener('resize', onResize);
  }, []);

  const handleResizeStart = (e: React.PointerEvent<HTMLDivElement>) => {
    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    resizeStateRef.current = { startX: e.clientX, startWidth: width };
    setResizing(true);
  };

  const handleResizeMove = (e: React.PointerEvent<HTMLDivElement>) => {
    const state = resizeStateRef.current;
    if (!state) return;
    setWidth(clampWidth(state.startWidth + (state.startX - e.clientX)));
  };

  const handleResizeEnd = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!resizeStateRef.current) return;
    resizeStateRef.current = null;
    if (e.currentTarget.hasPointerCapture(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId);
    }
    setResizing(false);
    setWidth((w) => {
      const clamped = clampWidth(w);
      try {
        window.localStorage.setItem(WIDTH_STORAGE_KEY, String(clamped));
      } catch {
        /* storage unavailable — width still applies for this session */
      }
      return clamped;
    });
  };

  const platforms = useMemo(
    () => Array.from(new Set(sessions.map((s) => s.platform).filter(Boolean))) as string[],
    [sessions],
  );

  const filteredSessions = useMemo(() => {
    const q = query.trim().toLowerCase();
    return sessions.filter((s) => {
      if (chatTypeFilter !== 'all' && s.chat_type !== chatTypeFilter) return false;
      if (platformFilter !== 'all' && s.platform !== platformFilter) return false;
      if (!q) return true;
      const haystack = [
        sessionTitle(s),
        s.last_message?.content,
        s.platform,
        s.chat_type,
        s.user_name,
        s.chat_name,
      ].filter(Boolean).join(' ').toLowerCase();
      return haystack.includes(q);
    });
  }, [sessions, query, chatTypeFilter, platformFilter]);

  const filterChipClass = (active: boolean) => cn(
    'px-2 py-0.5 rounded-full text-xs font-medium transition-colors whitespace-nowrap',
    active
      ? 'bg-accent/15 text-accent ring-1 ring-accent/30'
      : 'bg-gray-100 dark:bg-white/[0.06] text-gray-500 dark:text-gray-400 hover:bg-gray-200/80 dark:hover:bg-white/[0.1]',
  );

  return (
    <>
      {/* Backdrop */}
      {open && (
        <div className="fixed inset-0 bg-black/20 dark:bg-black/40 z-40 transition-opacity" onClick={onClose} />
      )}

      {/* Drawer */}
      <div
        inert={!open}
        style={{ width, maxWidth: '100vw' }}
        className={cn(
          'fixed top-0 right-0 h-full z-50 flex flex-col ease-out',
          'bg-menu shadow-pop border-l border-gray-200/80 dark:border-white/[0.08]',
          resizing ? 'select-none' : 'transition-transform duration-300',
          open ? 'translate-x-0' : 'translate-x-full',
        )}
      >
        {/* Resize handle */}
        <div
          role="separator"
          aria-orientation="vertical"
          onPointerDown={handleResizeStart}
          onPointerMove={handleResizeMove}
          onPointerUp={handleResizeEnd}
          onPointerCancel={handleResizeEnd}
          onDoubleClick={() => {
            setWidth(clampWidth(DEFAULT_DRAWER_WIDTH));
            try {
              window.localStorage.removeItem(WIDTH_STORAGE_KEY);
            } catch {
              /* ignore */
            }
          }}
          className={cn(
            'absolute left-0 top-0 h-full w-1.5 -translate-x-1/2 cursor-col-resize z-10 touch-none',
            'transition-colors hover:bg-accent/40',
            resizing && 'bg-accent/60',
          )}
        />

        {/* Header */}
        <div className="flex items-center justify-between px-4 h-14 border-b border-gray-200/80 dark:border-white/[0.08] shrink-0">
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white">{t('chat.sessions')}</h3>
          <div className="flex items-center gap-1">
            {onNewSession && (
              <button
                type="button"
                onClick={onNewSession}
                className="p-1.5 rounded-lg text-gray-400 hover:text-accent hover:bg-accent/10 transition-colors"
                title={t('cmd.new')}
                aria-label={t('cmd.new')}
              >
                <PlusIcon size={16} />
              </button>
            )}
            <button
              type="button"
              onClick={onClose}
              aria-label={t('common.close')}
              className="p-1.5 rounded-lg text-gray-400 hover:text-gray-600 dark:hover:text-gray-200 hover:bg-gray-100 dark:hover:bg-white/[0.06] transition-colors"
            >
              <XIcon size={16} />
            </button>
          </div>
        </div>

        {/* Search & filters */}
        {open && (
        <div className="px-3 pt-3 pb-2 space-y-2 border-b border-gray-200/60 dark:border-white/[0.06] shrink-0">
          <div className="relative">
            <MagnifyingGlassIcon size={16} className="absolute left-2.5 top-1/2 -translate-y-1/2 text-gray-400 pointer-events-none" />
            <input
              type="text"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder={t('chat.searchSessions')}
              className="w-full pl-8 pr-7 py-1.5 text-xs rounded-lg border border-gray-200 dark:border-white/[0.08] bg-white dark:bg-white/[0.04] text-gray-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-accent/40 focus:border-accent transition-colors placeholder:text-gray-400"
            />
            {query && (
              <button
                type="button"
                onClick={() => setQuery('')}
                className="absolute right-2 top-1/2 -translate-y-1/2 p-0.5 rounded text-gray-400 hover:text-gray-600 dark:hover:text-gray-200"
              >
                <XIcon size={16} />
              </button>
            )}
          </div>
          <div className="flex flex-wrap items-center gap-1">
            {([
              ['all', t('chat.filterAll')],
              ['group', t('sessions.group')],
              ['direct', t('sessions.direct')],
            ] as ['all' | 'group' | 'direct', string][]).map(([value, label]) => (
              <button
                key={value}
                type="button"
                onClick={() => setChatTypeFilter(value)}
                className={filterChipClass(chatTypeFilter === value)}
              >
                {label}
              </button>
            ))}
            {platforms.length > 1 && (
              <>
                <span className="w-px h-3 bg-gray-200 dark:bg-white/[0.12] mx-0.5" />
                {platforms.map((platform) => (
                  <button
                    key={platform}
                    type="button"
                    onClick={() => setPlatformFilter((p) => (p === platform ? 'all' : platform))}
                    className={filterChipClass(platformFilter === platform)}
                  >
                    {platform}
                  </button>
                ))}
              </>
            )}
          </div>
        </div>
        )}

        {/* Session list */}
        <div className="flex-1 overflow-y-auto py-2 px-2">
          {sessions.length === 0 ? (
            <div className="text-center text-sm text-gray-400 py-8">{t('sessions.noSessions')}</div>
          ) : filteredSessions.length === 0 ? (
            <div className="text-center text-sm text-gray-400 py-8">{t('chat.noMatchingSessions')}</div>
          ) : (
            filteredSessions.map((s) => {
              const isCurrent = s.id === currentSessionId;
              return (
                <button
                  key={s.id}
                  type="button"
                  onClick={() => onSelect(s)}
                  className={cn(
                    'w-full text-left p-3 rounded-xl mb-1 transition-all duration-200',
                    isCurrent
                      ? 'bg-accent/10 ring-1 ring-accent/30'
                      : 'hover:bg-gray-100/80 dark:hover:bg-white/[0.04]',
                  )}
                >
                  <div className="flex items-start justify-between gap-2 mb-1">
                    <div className="flex items-center gap-1.5 min-w-0">
                      <ChatCircleIcon
                        size={16}
                        className={cn(s.live ? 'text-accent' : 'text-gray-400', 'shrink-0')}
                      />
                      <span className="text-sm font-medium text-gray-900 dark:text-white truncate">
                        {sessionTitle(s, t('sessions.unnamed'))}
                      </span>
                      {s.live && <span className="h-1.5 w-1.5 shrink-0 rounded-full bg-current" />}
                    </div>
                    <span className="text-xs text-gray-400 shrink-0 mt-0.5">
                      {timeAgo(s.updated_at || s.created_at)}
                    </span>
                  </div>

                  {s.last_message && (
                    <p className="text-xs text-gray-500 dark:text-gray-400 line-clamp-1 leading-relaxed mb-1.5 pl-5">
                      {s.last_message.role === 'user' ? (
                        <UserIcon size={16} className="inline mr-0.5 -mt-0.5 opacity-60" />
                      ) : (
                        <RobotIcon size={16} className="inline mr-0.5 -mt-0.5 opacity-60" />
                      )}
                      {s.last_message.content.replace(/\n/g, ' ').slice(0, 80)}
                    </p>
                  )}

                  <div className="flex items-center gap-1.5 pl-5">
                    {s.chat_type === 'group' && (
                      <Badge variant="success" className="text-xs px-1 py-0 gap-1">
                        <UsersIcon size={16} /> {t('sessions.group')}
                      </Badge>
                    )}
                    {s.chat_type === 'direct' && (
                      <Badge className="text-xs px-1 py-0 gap-1">
                        <UserIcon size={16} /> {t('sessions.direct')}
                      </Badge>
                    )}
                    {s.platform && <Badge variant="info" className="text-xs px-1 py-0">{s.platform}</Badge>}
                    <span className="text-xs text-gray-400 ml-auto">{s.history_count} msgs</span>
                  </div>
                </button>
              );
            })
          )}
        </div>
      </div>
    </>
  );
}
