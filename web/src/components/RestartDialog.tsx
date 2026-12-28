import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, ErrorNotice, Modal, ModalFooter } from '@/components/ui';
import { restartSystem } from '@/api/status';
import { restartAndWait, waitForService, type RestartResult } from '@/lib/waitForService';

interface Props {
  open: boolean;
  title: string;
  /** Why a restart is needed, or what it interrupts. */
  message: string;
  /** The button that leaves the service running. */
  laterLabel: string;
  /** Called when the user leaves without a restart, or the service is back: `restarted` says which. */
  onClose: (restarted: boolean) => void;
}

/** Offers to restart cc-connect and waits until it answers again. */
export default function RestartDialog({ open, ...props }: Props) {
  return open ? <OpenRestart {...props} /> : null;
}

function OpenRestart({ title, message, laterLabel, onClose }: Omit<Props, 'open'>) {
  const { t } = useTranslation();
  const [restarting, setRestarting] = useState(false);
  const [result, setResult] = useState<RestartResult | null>(null);

  const restart = async () => {
    setRestarting(true);
    const next = await restartAndWait(restartSystem, () => waitForService(8000), { accepted: result === 'no-answer' });
    setRestarting(false);
    if (next === 'done') onClose(true);
    else setResult(next);
  };

  return (
    <Modal open role="alertdialog" busy={restarting} onClose={() => onClose(false)} title={title} className="md:max-w-sm">
      <div className="space-y-4">
        <div role="status" className="text-ink-2">
          {restarting ? t('setup.restarting') : result === null && message}
        </div>
        {!restarting && result !== null && (
          <ErrorNotice title={t(result === 'rejected' ? 'errors.restart' : 'errors.restartNoAnswer')} message="" />
        )}
        <ModalFooter>
          <Button variant="secondary" disabled={restarting} onClick={() => onClose(false)}>{laterLabel}</Button>
          <Button loading={restarting} onClick={restart} data-autofocus>{result ? t('setup.retry') : t('setup.restartNow')}</Button>
        </ModalFooter>
      </div>
    </Modal>
  );
}
