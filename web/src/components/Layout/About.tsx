import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { getStatus } from '@/api/status';
import { onRefresh } from '@/lib/refresh';
import { cn } from '@/lib/utils';

/** The running version and a link to the project. */
export default function About({ className }: { className?: string }) {
  const { t } = useTranslation();
  const [version, setVersion] = useState('');

  useEffect(() => {
    // Without an answer the version is left out; the pages report what went wrong.
    const load = () => getStatus().then((s) => setVersion((s.version || '').replace(/^v/, '')), () => {});
    load();
    return onRefresh(load);
  }, []);

  return (
    <div className={cn('flex items-center justify-between gap-3 text-xs text-ink-3', className)}>
      <span className="min-w-0 truncate">{version && t('nav.version', { version })}</span>
      <a
        href="https://github.com/chenhg5/cc-connect"
        target="_blank"
        rel="noopener noreferrer"
        className="relative rounded after:absolute after:-inset-x-1 after:-inset-y-3.5 hover:text-ink hover:underline md:after:hidden"
      >
        GitHub
      </a>
    </div>
  );
}
