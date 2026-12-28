import type { ReactNode } from 'react';
import { Link, NavLink, useMatch } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { FolderIcon, FolderOpenIcon, type Icon } from '@phosphor-icons/react';
import { Marker } from '@/components/ui';
import type { NavProject, NavStatus } from '@/hooks/useNavStatus';
import { cn } from '@/lib/utils';
import { chatTitle } from '@/lib/chatText';
import { chatPath, projectPath } from '@/lib/paths';
import { shortTime } from '@/lib/shortTime';
import Logo from './Logo';
import { places, type Place } from './places';
import StatusCard from './StatusCard';

interface ItemProps {
  to: string;
  icon: Icon;
  children: ReactNode;
  end?: boolean;
  /** Shown at the right edge. */
  aside?: ReactNode;
}

function Item({ to, icon: ItemIcon, children, end, aside }: ItemProps) {
  return (
    <NavLink
      to={to}
      end={end}
      className={({ isActive }) => cn(
        'group relative isolate flex h-8 items-center gap-2.5 rounded-md px-2.5 text-sm transition-colors duration-100',
        isActive ? 'font-medium text-ink' : 'text-ink-2 hover:bg-hover hover:text-ink active:bg-press',
      )}
    >
      {({ isActive }) => (
        <>
          {isActive && <Marker group="sidebar" className="bg-card shadow-sm dark:bg-selected dark:shadow-none" />}
          <ItemIcon size={18} className="shrink-0" />
          <span className="min-w-0 flex-1 truncate">{children}</span>
          {aside}
        </>
      )}
    </NavLink>
  );
}

/** A project, and its latest chats when the project or one of its chats is open. */
function Project({ project: { name, lastActive, chats = [] }, open, openChat }: { project: NavProject; open: boolean; openChat?: string }) {
  const { t, i18n } = useTranslation();
  return (
    <li>
      <Item
        to={projectPath(name)}
        icon={open ? FolderOpenIcon : FolderIcon}
        aside={<time dateTime={lastActive} className="shrink-0 text-xs font-normal text-ink-3">{shortTime(lastActive, i18n.language)}</time>}
      >
        {name}
      </Item>
      {open && chats.length > 0 && (
        <ul className="enter">
          {chats.map((chat) => (
            // The line from the folder runs down and bends to each chat.
            <li key={chat.id} className={cn(
              'relative pl-9',
              'before:absolute before:left-[18px] before:top-0 before:h-4 before:w-3 before:rounded-bl-md before:border-b before:border-l before:border-control-line',
              'after:absolute after:bottom-0 after:left-[18px] after:top-0 after:border-l after:border-control-line last:after:hidden',
            )}>
              <Link
                to={chatPath(name, chat.id)}
                aria-current={chat.id === openChat ? 'true' : undefined}
                className="flex h-8 items-center rounded-md px-2 text-ui text-ink-2 transition-colors duration-100 hover:bg-hover hover:text-ink active:bg-press aria-[current]:font-medium aria-[current]:text-ink"
              >
                <span className="truncate">{chatTitle(chat, t('chat.untitled'))}</span>
              </Link>
            </li>
          ))}
        </ul>
      )}
    </li>
  );
}

/** The navigation from tablet width up. Phones have the TabBar. */
export default function Sidebar({ projects, failedJobs, server }: NavStatus) {
  const { t } = useTranslation();
  const chat = useMatch('/chats/:name/:session?')?.params;
  const openProject = useMatch('/projects/:name')?.params.name ?? chat?.name;
  const place = (key: Place, aside?: ReactNode) => (
    <Item to={places[key].path} icon={places[key].icon} end={key === 'home'} aside={aside}>{t(`nav.${key}`)}</Item>
  );

  return (
    <aside className="hidden w-60 shrink-0 select-none flex-col bg-side md:flex">
      <div className="flex h-16 shrink-0 items-center gap-2.5 px-5 text-base font-semibold tracking-tight">
        <Logo className="h-7 w-7" /> CC-Connect
      </div>
      <nav aria-label={t('nav.navigation')} className="flex min-h-0 flex-1 flex-col px-3">
        <div className="space-y-0.5 pb-4">
          {place('home')}
          {place('chats')}
          {place('schedule', failedJobs > 0 && (
            <span className="shrink-0 rounded bg-bad/10 px-1.5 text-xs text-bad">{t('nav.failed', { count: failedJobs })}</span>
          ))}
        </div>
        <div>
          <NavLink
            to={places.projects.path}
            end
            className={({ isActive }) => cn(
              'relative isolate flex h-8 items-center justify-between rounded-md px-2.5 text-xs transition-colors duration-100',
              isActive ? 'text-ink' : 'text-ink-3 hover:bg-hover hover:text-ink active:bg-press',
            )}
          >
            {({ isActive }) => (
              <>
                {isActive && <Marker group="sidebar" className="bg-card shadow-sm dark:bg-selected dark:shadow-none" />}
                {t('nav.projects')}
                {projects.length > 0 && <span aria-hidden="true">{projects.length}</span>}
              </>
            )}
          </NavLink>
        </div>
        <ul className="-mx-3 min-h-0 flex-1 space-y-0.5 overflow-y-auto overscroll-contain px-3 py-1 [scrollbar-width:thin]">
          {projects.map((project) => (
            <Project key={project.name} project={project} open={project.name === openProject} openChat={chat?.session} />
          ))}
        </ul>
        <div className="shrink-0 pt-2">{place('settings')}</div>
      </nav>
      <StatusCard server={server} />
    </aside>
  );
}
