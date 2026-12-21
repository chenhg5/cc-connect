import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Modal } from '@/components/ui';
import { restartSystem } from '@/api/status';
import { waitForService } from '@/lib/waitForService';

interface Props {
  open: boolean;
  /** Called when the user chooses Later, closes the window, or the restart has finished. */
  onClose: () => void;
}

export default function RestartRequiredModal({ open, onClose }: Props) {
  const { t } = useTranslation();
  const [restarting, setRestarting] = useState(false);
  const [failed, setFailed] = useState(false);

  const close = () => {
    setFailed(false);
    onClose();
  };

  const handleRestart = async () => {
    setRestarting(true);
    setFailed(false);
    try {
      await restartSystem();
      await waitForService(8000);
      close();
    } catch {
      setFailed(true);
    } finally {
      setRestarting(false);
    }
  };

  return (
    <Modal open={open} onClose={() => { if (!restarting) close(); }} title={t('setup.restartRequired')}>
      <div className="space-y-4 py-2">
        <p className="text-sm text-gray-600 dark:text-gray-400" role="status">
          {restarting ? t('setup.restarting') : failed ? t('errors.restart') : t('setup.restartHint')}
        </p>
        <div className="flex justify-end gap-2">
          <Button variant="secondary" disabled={restarting} onClick={close}>{t('setup.later')}</Button>
          <Button loading={restarting} onClick={handleRestart}>{t('setup.restartNow')}</Button>
        </div>
      </div>
    </Modal>
  );
}
