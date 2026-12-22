import { useEffect, useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ArrowClockwiseIcon,
  ArrowCounterClockwiseIcon,
  CaretDownIcon,
  CaretRightIcon,
  FileCodeIcon,
  SlidersHorizontalIcon,
} from '@phosphor-icons/react';
import { Card, Button, ConfirmDialog, Loading } from '@/components/ui';
import { reloadConfig } from '@/api/status';
import { toast } from '@/store/toast';
import RestartDialog from '@/components/RestartDialog';
import api from '@/api/client';
import GlobalSettings from './GlobalSettings';

export default function SystemConfig() {
  const { t } = useTranslation();
  const [content, setContent] = useState('');
  const [format, setFormat] = useState<'toml' | 'json'>('toml');
  const [loading, setLoading] = useState(true);
  const [showRaw, setShowRaw] = useState(false);
  const [asking, setAsking] = useState<'restart' | 'reload' | null>(null);

  const fetchConfig = useCallback(async () => {
    setLoading(true);
    try {
      const text = await api.raw('/config');
      const trimmed = text.trim();
      if (trimmed.startsWith('{') || trimmed.startsWith('[')) {
        try {
          const obj = JSON.parse(trimmed);
          setContent(JSON.stringify(obj, null, 2));
          setFormat('json');
        } catch {
          setContent(text);
          setFormat('toml');
        }
      } else {
        setContent(text);
        setFormat('toml');
      }
    } catch {
      setContent('');
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetchConfig();
    const handler = () => fetchConfig();
    window.addEventListener('cc:refresh', handler);
    return () => window.removeEventListener('cc:refresh', handler);
  }, [fetchConfig]);

  const handleReload = async () => {
    await reloadConfig();
    toast(t('system.reloaded'));
    fetchConfig();
  };

  return (
    <div className="space-y-6 animate-fade-in ">
      {/* Actions */}
      <div className="flex flex-wrap gap-3">
        <Button variant="secondary" onClick={() => setAsking('reload')}><ArrowClockwiseIcon size={16} /> {t('system.reload')}</Button>
        <Button variant="danger" onClick={() => setAsking('restart')}><ArrowCounterClockwiseIcon size={16} /> {t('system.restart')}</Button>
      </div>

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
          <span className="text-xs font-mono text-gray-400 bg-gray-100 dark:bg-gray-800 px-1.5 py-0.5 rounded uppercase">
            {format}
          </span>
        </button>
        {showRaw && (
          <div className="mt-3">
            {loading ? (
              <Loading />
            ) : (
              <pre className="text-xs text-gray-700 dark:text-gray-300 bg-gray-50 dark:bg-gray-900/50 rounded-lg p-4 overflow-auto max-h-[65vh] font-mono leading-relaxed whitespace-pre">
                {content || t('common.noData')}
              </pre>
            )}
          </div>
        )}
      </Card>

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
