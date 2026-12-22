import { useTranslation } from 'react-i18next';
import { NavLink, Outlet, useLocation } from 'react-router-dom';
import { CaretRightIcon } from '@phosphor-icons/react';
import { Marker } from '@/components/ui';
import Page from '@/components/Layout/Page';
import { cn } from '@/lib/utils';

const sections = [
  { key: 'general', path: '/settings' },
  { key: 'providers', path: '/settings/providers' },
  { key: 'skills', path: '/settings/skills' },
];

/** The sections of Settings. A phone lists the others above General, and each of them has a way back. */
export default function SettingsLayout() {
  const { t } = useTranslation();
  const { pathname } = useLocation();
  const current = sections.find(({ path }) => path === pathname.replace(/\/+$/, '')) ?? sections[0];
  const first = current === sections[0];

  return (
    <Page title={t(first ? 'nav.settings' : `nav.${current.key}`)} back={first ? undefined : '/settings'}>
      <div className="md:flex md:gap-10">
        <nav
          aria-label={t('nav.settingsSections')}
          className={cn(
            'mb-5 divide-y divide-line rounded-lg bg-group px-3.5 md:mb-0 md:block md:w-40 md:shrink-0 md:divide-y-0 md:bg-transparent md:px-0',
            !first && 'hidden',
          )}
        >
          {sections.map(({ key, path }) => (
            <NavLink
              key={key}
              to={path}
              end
              className={cn(
                'flex h-12 items-center justify-between text-base md:mb-px md:h-8 md:rounded-md md:px-2 md:text-sm',
                'relative isolate md:hover:bg-hover md:active:bg-press aria-[current=page]:hidden md:aria-[current=page]:flex',
                'md:aria-[current=page]:font-medium',
              )}
            >
              {path === current.path && <Marker group="settings" />}
              {t(`nav.${key}`)}
              <CaretRightIcon size={16} className="text-ink-3 md:hidden" />
            </NavLink>
          ))}
        </nav>
        <div className="min-w-0 flex-1">
          <Outlet />
        </div>
      </div>
    </Page>
  );
}
