import { Outlet, useMatch } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useNavStatus } from '@/hooks/useNavStatus';
import { usePageFocus } from '@/hooks/usePageFocus';
import Sidebar from './Sidebar';
import TabBar from './TabBar';

/** The frame around every page: the navigation and the page itself, which is built from `Page`. */
export default function Layout() {
  const { t } = useTranslation();
  usePageFocus();
  const status = useNavStatus();
  // An open chat needs the height, above all with the keyboard on screen. Its back button leads out.
  const inChat = useMatch('/chats/:name/*');

  return (
    <div className="flex h-screen flex-col overflow-hidden bg-canvas md:bg-side pl-[env(safe-area-inset-left)] pr-[env(safe-area-inset-right)] supports-[height:100dvh]:h-dvh md:flex-row">
      <a
        href="#content"
        className="fixed left-2 top-2 z-50 -translate-y-24 rounded-md bg-menu px-3 py-2 text-sm font-medium shadow-pop focus:translate-y-0"
      >
        {t('nav.skip')}
      </a>
      <Sidebar {...status} />
      <main id="content" tabIndex={-1} className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-canvas outline-none md:my-2 md:mr-2 md:rounded-lg md:border md:border-line">
        <Outlet />
      </main>
      {!inChat && <TabBar failedJobs={status.failedJobs} />}
    </div>
  );
}
