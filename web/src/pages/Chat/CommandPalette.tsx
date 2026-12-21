import { useState, useRef, useEffect, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ArrowCircleUpIcon,
  ArrowsLeftRightIcon,
  BookOpenIcon,
  BrainIcon,
  ClockCounterClockwiseIcon,
  CpuIcon,
  EyeIcon,
  FolderOpenIcon,
  GearSixIcon,
  HeartbeatIcon,
  InfoIcon,
  ListBulletsIcon,
  MagnifyingGlassIcon,
  NotePencilIcon,
  PulseIcon,
  QuestionIcon,
  StackIcon,
  StethoscopeIcon,
  StopIcon,
  TagIcon,
  TerminalWindowIcon,
  TimerIcon,
  TranslateIcon,
  TrashIcon,
  UserIcon,
} from '@phosphor-icons/react';
import { cn } from '@/lib/utils';
import { isComposing } from '@/lib/ime';

export interface SlashCommand {
  cmd: string;
  labelKey: string;
  icon: React.ElementType;
  group: 'session' | 'settings' | 'info' | 'advanced';
  local?: boolean; // handled locally, not sent to bridge
}

export const slashCommands: SlashCommand[] = [
  // Session
  { cmd: '/new', labelKey: 'cmd.new', icon: NotePencilIcon, group: 'session' },
  { cmd: '/list', labelKey: 'cmd.list', icon: ListBulletsIcon, group: 'session' },
  { cmd: '/switch', labelKey: 'cmd.switch', icon: ArrowsLeftRightIcon, group: 'session' },
  { cmd: '/current', labelKey: 'cmd.current', icon: EyeIcon, group: 'session' },
  { cmd: '/history', labelKey: 'cmd.history', icon: ClockCounterClockwiseIcon, group: 'session' },
  { cmd: '/stop', labelKey: 'cmd.stop', icon: StopIcon, group: 'session' },
  // Settings
  { cmd: '/model', labelKey: 'cmd.model', icon: BrainIcon, group: 'settings' },
  { cmd: '/reasoning', labelKey: 'cmd.reasoning', icon: CpuIcon, group: 'settings' },
  { cmd: '/mode', labelKey: 'cmd.mode', icon: StackIcon, group: 'settings' },
  { cmd: '/lang', labelKey: 'cmd.lang', icon: TranslateIcon, group: 'settings' },
  { cmd: '/provider', labelKey: 'cmd.provider', icon: PulseIcon, group: 'settings' },
  // Info
  { cmd: '/status', labelKey: 'cmd.status', icon: InfoIcon, group: 'info' },
  { cmd: '/help', labelKey: 'cmd.help', icon: QuestionIcon, group: 'info' },
  { cmd: '/doctor', labelKey: 'cmd.doctor', icon: StethoscopeIcon, group: 'info' },
  { cmd: '/version', labelKey: 'cmd.version', icon: TagIcon, group: 'info' },
  { cmd: '/whoami', labelKey: 'cmd.whoami', icon: UserIcon, group: 'info' },
  { cmd: '/commands', labelKey: 'cmd.commands', icon: TerminalWindowIcon, group: 'info' },
  // Advanced
  { cmd: '/dir', labelKey: 'cmd.dir', icon: FolderOpenIcon, group: 'advanced' },
  { cmd: '/cron', labelKey: 'cmd.cron', icon: TimerIcon, group: 'advanced' },
  { cmd: '/heartbeat', labelKey: 'cmd.heartbeat', icon: HeartbeatIcon, group: 'advanced' },
  { cmd: '/alias', labelKey: 'cmd.alias', icon: TagIcon, group: 'advanced' },
  { cmd: '/config', labelKey: 'cmd.config', icon: GearSixIcon, group: 'advanced' },
  { cmd: '/skills', labelKey: 'cmd.skills', icon: BookOpenIcon, group: 'advanced' },
  { cmd: '/upgrade', labelKey: 'cmd.upgrade', icon: ArrowCircleUpIcon, group: 'advanced' },
  { cmd: '/delete-mode', labelKey: 'cmd.deleteMode', icon: TrashIcon, group: 'advanced' },
];

const groupOrder: { key: string; labelKey: string }[] = [
  { key: 'session', labelKey: 'cmd.groupSession' },
  { key: 'settings', labelKey: 'cmd.groupSettings' },
  { key: 'info', labelKey: 'cmd.groupInfo' },
  { key: 'advanced', labelKey: 'cmd.groupAdvanced' },
];

interface Props {
  open: boolean;
  onClose: () => void;
  onSelect: (cmd: SlashCommand) => void;
  anchorRef: React.RefObject<HTMLElement | null>;
}

export default function CommandPalette({ open, onClose, onSelect, anchorRef }: Props) {
  const { t } = useTranslation();
  const [query, setQuery] = useState('');
  const [activeIdx, setActiveIdx] = useState(0);
  const panelRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);

  const filtered = useMemo(() => {
    if (!query) return slashCommands;
    const q = query.toLowerCase().replace(/^\//, '');
    return slashCommands.filter(
      (c) => c.cmd.toLowerCase().includes(q) || t(c.labelKey).toLowerCase().includes(q),
    );
  }, [query, t]);

  useEffect(() => {
    if (open) {
      setQuery('');
      setActiveIdx(0);
      setTimeout(() => searchRef.current?.focus(), 50);
    }
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const handleClick = (e: MouseEvent) => {
      if (panelRef.current && !panelRef.current.contains(e.target as Node) &&
          anchorRef.current && !anchorRef.current.contains(e.target as Node)) {
        onClose();
      }
    };
    document.addEventListener('mousedown', handleClick);
    return () => document.removeEventListener('mousedown', handleClick);
  }, [open, onClose, anchorRef]);

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (isComposing(e)) return;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setActiveIdx((i) => Math.min(i + 1, filtered.length - 1));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      setActiveIdx((i) => Math.max(i - 1, 0));
    } else if (e.key === 'Enter' && filtered[activeIdx]) {
      e.preventDefault();
      onSelect(filtered[activeIdx]);
    } else if (e.key === 'Escape') {
      onClose();
    }
  };

  if (!open) return null;

  const grouped = groupOrder
    .map((g) => ({
      ...g,
      items: filtered.filter((c) => c.group === g.key),
    }))
    .filter((g) => g.items.length > 0);

  let flatIdx = 0;

  return (
    <div
      ref={panelRef}
      className={cn(
        'absolute bottom-full left-0 mb-2 w-80 max-h-[420px] flex flex-col rounded-xl overflow-hidden z-50',
        'bg-menu shadow-pop',
        'animate-in slide-in-from-bottom-2 fade-in duration-200',
      )}
    >
      <div className="px-3 pt-3 pb-2">
        <div className="flex items-center gap-2 px-2.5 py-2 rounded-lg bg-gray-100/80 dark:bg-white/[0.06] border border-gray-200/50 dark:border-white/[0.05]">
          <MagnifyingGlassIcon size={16} className="text-gray-400 shrink-0" />
          <input
            ref={searchRef}
            value={query}
            onChange={(e) => { setQuery(e.target.value); setActiveIdx(0); }}
            onKeyDown={handleKeyDown}
            placeholder={t('cmd.search', 'Search commands...')}
            aria-label={t('cmd.search', 'Search commands...')}
            className="flex-1 bg-transparent text-sm text-gray-900 dark:text-white placeholder:text-gray-400 outline-none"
          />
        </div>
      </div>
      <div className="flex-1 overflow-y-auto px-1.5 pb-2">
        {grouped.map((g) => (
          <div key={g.key} className="mb-1">
            <div className="px-2.5 py-1.5 text-xs font-semibold uppercase tracking-wider text-gray-400 dark:text-gray-500">
              {t(g.labelKey)}
            </div>
            {g.items.map((cmd) => {
              const idx = flatIdx++;
              const Icon = cmd.icon;
              return (
                <button
                  key={cmd.cmd}
                  type="button"
                  onClick={() => onSelect(cmd)}
                  onMouseEnter={() => setActiveIdx(idx)}
                  className={cn(
                    'w-full flex items-center gap-2.5 px-2.5 py-2 rounded-lg text-sm transition-colors',
                    idx === activeIdx
                      ? 'bg-accent/15 text-gray-900 dark:text-white'
                      : 'text-gray-700 dark:text-gray-300 hover:bg-gray-100/80 dark:hover:bg-white/[0.06]',
                  )}
                >
                  <Icon size={16} className={idx === activeIdx ? 'text-accent' : 'text-gray-400'} />
                  <span className="font-mono text-xs text-gray-500 dark:text-gray-400 w-24 text-left">{cmd.cmd}</span>
                  <span className="flex-1 text-left truncate">{t(cmd.labelKey)}</span>
                </button>
              );
            })}
          </div>
        ))}
        {filtered.length === 0 && (
          <div className="text-center text-sm text-gray-400 py-6">{t('common.noData')}</div>
        )}
      </div>
    </div>
  );
}
