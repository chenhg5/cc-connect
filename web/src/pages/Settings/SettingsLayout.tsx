import { useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { NavLink, Outlet, useLocation } from 'react-router-dom';
import { Marker } from '@/components/ui';
import { tabClass, tabMarkerClass, tabRowClass, useTabInView } from '@/components/ui/Tabs';
import Page from '@/components/Layout/Page';

const sections = [
  { key: 'general', path: '/settings' },
  { key: 'providers', path: '/settings/providers' },
  { key: 'skills', path: '/settings/skills' },
];

/** The sections of Settings, as links that look like the tabs of a project. */
export default function SettingsLayout() {
  const { t } = useTranslation();
  const { pathname } = useLocation();
  const current = sections.find(({ path }) => path === pathname.replace(/\/+$/, '')) ?? sections[0];
  const row = useRef<HTMLElement>(null);
  useTabInView(row, current.key);

  return (
    <Page
      title={t('nav.settings')}
      tabTitle={current === sections[0] ? undefined : t(`nav.${current.key}`)}
      subtitle={t(`nav.about.${current.key}`)}
    >
      <div>
        <nav ref={row} aria-label={t('nav.settingsSections')} className={tabRowClass}>
          {sections.map(({ key, path }) => (
            <NavLink key={key} to={path} end className={tabClass(path === current.path)}>
              {path === current.path && <Marker group="settings" className={tabMarkerClass} />}
              {t(`nav.${key}`)}
            </NavLink>
          ))}
        </nav>
        <div key={current.key} className="enter space-y-8">
          <Outlet />
        </div>
      </div>
    </Page>
  );
}
