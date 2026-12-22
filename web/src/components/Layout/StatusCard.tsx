import { GithubLogoIcon } from '@phosphor-icons/react';
import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import type { NavServer } from '@/hooks/useNavStatus';
import { formatDuration } from '@/lib/duration';
import { cn } from '@/lib/utils';

/** Whether everything works, at the bottom of the sidebar. It stays empty until the first answer. */
export default function StatusCard({ server }: { server?: NavServer }) {
  const { t, i18n } = useTranslation();
  if (!server) return <div className="m-3 h-[62px] shrink-0" />;
  const { reachable, version, uptime, problems } = server;

  return (
    <div className="m-3 shrink-0 rounded-lg border border-line bg-control px-3 py-2.5 shadow-sm">
      <p className="flex items-center gap-2 text-ui font-medium">
        <span aria-hidden="true" className={cn('h-2 w-2 shrink-0 rounded-full', reachable && !problems ? 'bg-ok' : 'bg-bad')} />
        {!reachable && <span className="min-w-0 truncate">{t('nav.unreachable')}</span>}
        {reachable && problems > 0 && <Link to="/" className="min-w-0 truncate rounded hover:underline">{t('nav.problems', { count: problems })}</Link>}
        {reachable && !problems && <span className="min-w-0 truncate">{t('nav.running', { time: formatDuration(uptime, i18n.language) })}</span>}
      </p>
      <div className="mt-0.5 flex h-5 items-center justify-between gap-2 pl-4 text-xs text-ink-3">
        <span className="min-w-0 truncate">{version && t('nav.version', { version })}</span>
        <a
          href="https://github.com/chenhg5/cc-connect"
          target="_blank"
          rel="noopener noreferrer"
          aria-label="GitHub"
          className="-mr-1 flex h-6 w-6 shrink-0 items-center justify-center rounded transition-colors duration-100 hover:bg-hover hover:text-ink"
        >
          <GithubLogoIcon size={16} />
        </a>
      </div>
    </div>
  );
}
