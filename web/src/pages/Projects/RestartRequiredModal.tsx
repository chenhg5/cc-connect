import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Modal } from '@/components/ui';
import { restartSystem } from '@/api/status';
import { restartAndWait, waitForService, type RestartResult } from '@/lib/waitForService';

interface Props {
  open: boolean;
  /** Called when the user chooses Later, closes the window, or the restart has finished. */
  onClose: () => void;
}

export default function RestartRequiredModal({ open, onClose }: Props) {
  const { t } = useTranslation();
  const [restarting, setRestarting] = useState(false);
  const [result, setResult] = useState<RestartResult | null>(null);

  const close = () => {
    setResult(null);
    onClose();
  };

  const handleRestart = async () => {
    setRestarting(true);
    const next = await restartAndWait(restartSystem, () => waitForService(8000), { accepted: result === 'no-answer' });
    setRestarting(false);
    if (next === 'done') close();
    else setResult(next);
  };

  return (
    <Modal open={open} onClose={() => { if (!restarting) close(); }} title={t('setup.restartRequired')}>
      <div className="space-y-4 py-2">
        <p className="text-sm text-gray-600 dark:text-gray-400" role="status">
          {restarting ? t('setup.restarting')
            : result === 'rejected' ? t('errors.restart')
            : result === 'no-answer' ? t('errors.restartNoAnswer')
            : t('setup.restartHint')}
        </p>
        <div className="flex justify-end gap-2">
          <Button variant="secondary" disabled={restarting} onClick={close}>{t('setup.later')}</Button>
          <Button loading={restarting} onClick={handleRestart}>{result ? t('setup.retry') : t('setup.restartNow')}</Button>
        </div>
      </div>
    </Modal>
  );
}
