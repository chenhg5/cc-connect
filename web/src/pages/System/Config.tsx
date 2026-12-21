import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ArrowClockwiseIcon,
  ArrowCounterClockwiseIcon,
  CaretDownIcon,
  CaretRightIcon,
  FileCodeIcon,
  SignOutIcon,
  SlidersHorizontalIcon,
} from '@phosphor-icons/react';
import { Card, Button, ConfirmDialog, LoadError, Loading, StaleNotice } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { reloadConfig } from '@/api/status';
import { useAuthStore } from '@/store/auth';
import { toast } from '@/store/toast';
import RestartDialog from '@/components/RestartDialog';
import api from '@/api/client';
import About from '@/components/Layout/About';
import Appearance from '@/pages/Settings/Appearance';
import GlobalSettings from './GlobalSettings';

async function loadRawConfig(signal: AbortSignal) {
  const text = await api.raw('/config', signal);
  if (/^\s*[{[]/.test(text)) {
    try {
      return { format: 'json', content: JSON.stringify(JSON.parse(text), null, 2) };
    } catch {
      // TOML can start with a bracket too.
    }
  }
  return { format: 'toml', content: text };
}

export default function SystemConfig() {
  const { t } = useTranslation();
  const logout = useAuthStore((s) => s.logout);
  const [showRaw, setShowRaw] = useState(false);
  const { data: raw, error, stale, reload } = useLoad(loadRawConfig, showRaw);
  const [asking, setAsking] = useState<'restart' | 'reload' | null>(null);

  const handleReload = async () => {
    await reloadConfig();
    toast(t('system.reloaded'));
    reload();
  };

  return (
    <div className="space-y-6 animate-fade-in ">
      {/* Actions */}
      <div className="flex flex-wrap gap-3">
        <Button variant="secondary" onClick={() => setAsking('reload')}><ArrowClockwiseIcon size={16} /> {t('system.reload')}</Button>
        <Button variant="danger" onClick={() => setAsking('restart')}><ArrowCounterClockwiseIcon size={16} /> {t('system.restart')}</Button>
        <Button variant="ghost" onClick={logout}><SignOutIcon size={16} /> {t('login.logout')}</Button>
      </div>

      <Appearance />

      {/* Global Settings */}
      <div>
        <div className="flex items-center gap-2 mb-4">
          <SlidersHorizontalIcon size={16} className="text-gray-400" />
          <h2 className="text-sm font-semibold text-gray-900 dark:text-white">{t('settings.title', 'Global Settings')}</h2>
        </div>
        <GlobalSettings />
      </div>

      {/* Raw Config (collapsible) */}
      <Card>
        <button
          type="button"
          onClick={() => setShowRaw(!showRaw)}
          className="flex items-center gap-2 w-full text-left"
        >
          {showRaw ? <CaretDownIcon size={16} className="text-gray-400" /> : <CaretRightIcon size={16} className="text-gray-400" />}
          <FileCodeIcon size={16} className="text-gray-400" />
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white">{t('system.rawConfig', 'Raw Config')}</h3>
          {raw && (
            <span className="text-xs font-mono text-gray-400 bg-gray-100 dark:bg-gray-800 px-1.5 py-0.5 rounded uppercase">
              {raw.format}
            </span>
          )}
        </button>
        {showRaw && (
          <div className="mt-3 space-y-3">
            {stale && <StaleNotice onRetry={reload} />}
            {!raw ? (
              error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />
            ) : (
              <pre className="text-xs text-gray-700 dark:text-gray-300 bg-gray-50 dark:bg-gray-900/50 rounded-lg p-4 overflow-auto max-h-[65vh] font-mono leading-relaxed whitespace-pre">
                {raw.content || t('common.noData')}
              </pre>
            )}
          </div>
        )}
      </Card>

      <About className="md:hidden" />

      <ConfirmDialog
        open={asking === 'reload'}
        title={t('system.reload')}
        confirmLabel={t('system.reload')}
        onConfirm={handleReload}
        onClose={() => setAsking(null)}
      >
        {t('system.reloadConfirm')}
      </ConfirmDialog>
      <RestartDialog
        open={asking === 'restart'}
        title={t('system.restart')}
        message={t('system.restartConfirm')}
        laterLabel={t('common.cancel')}
        onClose={(restarted) => {
          setAsking(null);
          if (restarted) toast(t('system.restarted'));
        }}
      />
    </div>
  );
}
