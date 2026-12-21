import type { ReactNode } from 'react';
import { NavLink } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { FolderIcon, type Icon } from '@phosphor-icons/react';
import type { NavProject } from '@/hooks/useNavStatus';
import { cn } from '@/lib/utils';
import { projectPath } from '@/lib/paths';
import { shortTime } from '@/lib/shortTime';
import About from './About';
import { places, type Place } from './places';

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
        'group flex h-8 items-center gap-2.5 rounded-md px-2 text-sm transition-colors duration-100',
        isActive ? 'bg-selected font-medium' : 'hover:bg-hover active:bg-press',
      )}
    >
      <ItemIcon size={16} className="shrink-0 text-ink-2 group-aria-[current=page]:text-ink" />
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {aside}
    </NavLink>
  );
}

/** The navigation from tablet width up. Phones have the TabBar. */
export default function Sidebar({ projects, failedJobs }: { projects: NavProject[]; failedJobs: number }) {
  const { t, i18n } = useTranslation();
  const place = (key: Place, aside?: ReactNode) => (
    <Item to={places[key].path} icon={places[key].icon} end={key === 'home'} aside={aside}>{t(`nav.${key}`)}</Item>
  );

  return (
    <aside className="hidden w-56 shrink-0 select-none flex-col border-r border-line bg-side md:flex">
      <div className="flex h-[52px] shrink-0 items-center px-4 text-sm font-semibold">CC-Connect</div>
      <nav aria-label={t('nav.navigation')} className="flex min-h-0 flex-1 flex-col px-2">
        <div className="space-y-px">
          {place('home')}
          {place('chats')}
          {place('schedule', failedJobs > 0 && (
            <span className="shrink-0 text-xs text-bad">{t('nav.failed', { count: failedJobs })}</span>
          ))}
        </div>
        <NavLink
          to={places.projects.path}
          end
          className={({ isActive }) => cn(
            'mt-4 flex h-7 shrink-0 items-center rounded-md px-2 text-xs font-medium transition-colors duration-100',
            isActive ? 'bg-selected text-ink' : 'text-ink-3 hover:bg-hover hover:text-ink active:bg-press',
          )}
        >
          {t('nav.projects')}
        </NavLink>
        <ul className="-mx-2 min-h-0 flex-1 space-y-px overflow-y-auto overscroll-contain px-2 py-1">
          {projects.map(({ name, lastActive }) => (
            <li key={name}>
              <Item
                to={projectPath(name)}
                icon={FolderIcon}
                aside={<time dateTime={lastActive} className="shrink-0 text-xs font-normal text-ink-3 group-aria-[current=page]:text-ink-2">{shortTime(lastActive, i18n.language)}</time>}
              >
                {name}
              </Item>
            </li>
          ))}
        </ul>
        <div className="shrink-0 pt-2">{place('settings')}</div>
      </nav>
      <About className="h-11 shrink-0 px-4" />
    </aside>
  );
}
