import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { getLiveUsage, type LiveUsage } from '@/api/status';
import { onRefresh } from '@/lib/refresh';
import { Section, boxClass } from '@/components/ui';

export default function LiveUsagePanel() {
  const { t } = useTranslation();
  const [usage, setUsage] = useState<LiveUsage | null>(null);
  const [unavailable, setUnavailable] = useState(false);

  useEffect(() => {
    let disposed = false;
    let pending = false;
    const update = async () => {
      if (document.hidden || pending) return;
      pending = true;
      try {
        const result = await getLiveUsage();
        if (!disposed) {
          setUsage(result);
          setUnavailable(false);
        }
      } catch {
        if (!disposed) setUnavailable(true);
      } finally {
        pending = false;
      }
    };
    void update();
    const id = window.setInterval(update, 5000);
    document.addEventListener('visibilitychange', update);
    const unregisterRefresh = onRefresh(update);
    return () => {
      disposed = true;
      window.clearInterval(id);
      document.removeEventListener('visibilitychange', update);
      unregisterRefresh();
    };
  }, []);

  return (
    <Section title={t('home.liveUsage')} hint={t(unavailable ? 'home.usageUnavailable' : 'home.usageRefresh')}>
      <div className={boxClass + ' p-4'}>
        <dl className="grid grid-cols-1 sm:grid-cols-3 gap-4">
          {[
            [t('home.activeUsers'), usage?.active_users, undefined],
            [t('home.runningUsers'), usage?.running_users, usage?.running_requests],
            [t('home.queuedUsers'), usage?.queued_users, usage?.queued_requests],
          ].map(([label, users, requests]) => (
            <div key={label}>
              <dt className="text-xs font-medium text-ink-2">{label}</dt>
              <dd className="mt-1 flex flex-wrap items-baseline gap-2">
                <span className="text-2xl font-bold tabular-nums text-ink">
                  {unavailable ? '—' : users ?? '—'}
                </span>
                {!unavailable && requests !== undefined && (
                  <span className="text-xs text-ink-2">
                    {t('home.requestCount', { value: requests })}
                  </span>
                )}
              </dd>
            </div>
          ))}
        </dl>
      </div>
    </Section>
  );
}
