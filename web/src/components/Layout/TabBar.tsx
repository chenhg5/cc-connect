import { NavLink } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { Marker } from '@/components/ui';
import { places, type Place } from './places';

/** The navigation on a phone. Wider windows have the Sidebar. */
export default function TabBar({ failedJobs }: { failedJobs: number }) {
  const { t } = useTranslation();
  return (
    <nav
      aria-label={t('nav.navigation')}
      className="grid shrink-0 select-none grid-cols-5 border-t border-line bg-side pb-[env(safe-area-inset-bottom)] md:hidden"
    >
      {(Object.keys(places) as Place[]).map((key) => {
        const { path, icon: PlaceIcon } = places[key];
        return (
          <NavLink
            key={key}
            to={path}
            end={key === 'home'}
            className="flex h-14 min-w-0 flex-col items-center justify-center gap-0.5 text-xs text-ink-3 -outline-offset-2 active:bg-press aria-[current=page]:font-semibold aria-[current=page]:text-ink"
          >
            {({ isActive }) => (
              <>
                <span className="relative isolate flex h-6 w-12 items-center justify-center rounded-full">
                  {isActive && <Marker group="tab-bar" />}
                  <PlaceIcon size={22} />
                  {key === 'schedule' && failedJobs > 0 && (
                    <span aria-hidden="true" className="absolute right-2 top-0 h-2 w-2 rounded-full bg-bad" />
                  )}
                </span>
                <span className="max-w-full truncate tracking-tight">{t(`nav.${key}`)}</span>
                {key === 'schedule' && failedJobs > 0 && <span className="sr-only">{t('nav.failed', { count: failedJobs })}</span>}
              </>
            )}
          </NavLink>
        );
      })}
    </nav>
  );
}
