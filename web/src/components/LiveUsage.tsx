import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Users } from 'lucide-react';
import { getLiveUsage, type LiveUsage } from '@/api/status';
import { Card } from '@/components/ui';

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
    window.addEventListener('cc:refresh', update);
    return () => {
      disposed = true;
      window.clearInterval(id);
      document.removeEventListener('visibilitychange', update);
      window.removeEventListener('cc:refresh', update);
    };
  }, []);

  return (
    <section>
      <div className="flex items-center justify-between mb-3">
        <h3 className="text-sm font-semibold text-gray-900 dark:text-white flex items-center gap-1.5">
          <Users size={14} className="text-gray-400" />
          {t('dashboard.liveUsage')}
        </h3>
        <span className="text-xs text-gray-500 dark:text-gray-400">
          {t(unavailable ? 'dashboard.usageUnavailable' : 'dashboard.usageRefresh')}
        </span>
      </div>
      <Card>
        <dl className="grid grid-cols-1 sm:grid-cols-3 gap-4">
          {[
            [t('dashboard.activeUsers'), usage?.active_users, undefined],
            [t('dashboard.runningUsers'), usage?.running_users, usage?.running_requests],
            [t('dashboard.queuedUsers'), usage?.queued_users, usage?.queued_requests],
          ].map(([label, users, requests]) => (
            <div key={label}>
              <dt className="text-xs font-medium text-gray-500 dark:text-gray-400">{label}</dt>
              <dd className="mt-1 flex flex-wrap items-baseline gap-2">
                <span className="text-2xl font-bold tabular-nums text-gray-900 dark:text-white">
                  {unavailable ? '—' : users ?? '—'}
                </span>
                {!unavailable && requests !== undefined && (
                  <span className="text-xs text-gray-500 dark:text-gray-400">
                    {t('dashboard.requestCount', { value: requests })}
                  </span>
                )}
              </dd>
            </div>
          ))}
        </dl>
      </Card>
    </section>
  );
}
