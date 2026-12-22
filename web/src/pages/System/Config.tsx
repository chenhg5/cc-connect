import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, ConfirmDialog, FieldRow, Fields, LoadError, Loading, Modal, Section } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { reloadConfig } from '@/api/status';
import { useAuthStore } from '@/store/auth';
import { toast } from '@/store/toast';
import { refreshAll } from '@/lib/refresh';
import RestartDialog from '@/components/RestartDialog';
import api from '@/api/client';
import About from '@/components/Layout/About';
import Appearance from '@/pages/Settings/Appearance';
import GlobalSettings from './GlobalSettings';

async function loadRawConfig(signal: AbortSignal) {
  const text = await api.raw('/config', signal);
  if (/^\s*[{[]/.test(text)) {
    try {
      return JSON.stringify(JSON.parse(text), null, 2);
    } catch {
      // TOML can start with a bracket too.
    }
  }
  return text;
}

export default function SystemConfig() {
  const { t } = useTranslation();
  const logout = useAuthStore((s) => s.logout);
  const [open, setOpen] = useState<'config' | 'restart' | 'reload' | null>(null);
  const close = () => setOpen(null);

  return (
    <>
      <Appearance />
      <GlobalSettings />

      <Section title={t('system.service')}>
        <Fields>
          <FieldRow label={t('system.config')} hint={t('system.configHint')}>
            <div className="flex gap-2 max-sm:flex-col">
              <Button variant="secondary" size="sm" onClick={() => setOpen('config')}>{t('system.show')}</Button>
              <Button variant="secondary" size="sm" onClick={() => setOpen('reload')}>{t('system.reload')}</Button>
            </div>
          </FieldRow>
          <FieldRow label="cc-connect" hint={t('system.restartHint')}>
            <Button variant="secondary" size="sm" onClick={() => setOpen('restart')}>{t('system.restart')}</Button>
          </FieldRow>
          <FieldRow label={t('system.browser')} hint={t('system.browserHint')}>
            <Button variant="secondary" size="sm" onClick={logout}>{t('login.logout')}</Button>
          </FieldRow>
        </Fields>
      </Section>

      <About className="md:hidden" />

      {open === 'config' && <ConfigDialog onClose={close} />}
      <ConfirmDialog
        open={open === 'reload'}
        title={t('system.reload')}
        confirmLabel={t('system.reload')}
        onConfirm={async () => {
          await reloadConfig();
          toast(t('system.reloaded'));
          refreshAll();
        }}
        onClose={close}
      >
        {t('system.reloadConfirm')}
      </ConfirmDialog>
      <RestartDialog
        open={open === 'restart'}
        title={t('system.restart')}
        message={t('system.restartConfirm')}
        laterLabel={t('common.cancel')}
        onClose={(restarted) => {
          close();
          if (restarted) toast(t('system.restarted'));
        }}
      />
    </>
  );
}

function ConfigDialog({ onClose }: { onClose: () => void }) {
  const { t } = useTranslation();
  const { data, error, reload } = useLoad(loadRawConfig);
  return (
    <Modal open onClose={onClose} title={t('system.config')} className="md:max-w-3xl">
      {data === undefined ? (
        error === undefined ? <Loading bare /> : <LoadError error={error} onRetry={reload} />
      ) : (
        <pre tabIndex={0} className="overflow-x-auto rounded-md border border-line bg-canvas p-4 font-mono text-xs text-ink">{data || t('common.noData')}</pre>
      )}
    </Modal>
  );
}
