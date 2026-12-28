import { useId, useState } from 'react';
import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from './Button';
import { ErrorNotice } from './ErrorNotice';
import { Modal, ModalFooter } from './Modal';

interface ConfirmDialogProps {
  open: boolean;
  title: string;
  /** What happens next, and to what. */
  children: ReactNode;
  confirmLabel: string;
  /** For something that can't be undone: the focus starts on Cancel. */
  danger?: boolean;
  /** Says that it didn't work, when `onConfirm` throws. The dialog then stays open for another try. */
  failedTitle?: string;
  onConfirm: () => Promise<unknown>;
  /** Called when the user cancels, and after `onConfirm` has worked. */
  onClose: () => void;
}

/** Asks before doing something, and shows there whether it worked. */
export function ConfirmDialog({ open, ...props }: ConfirmDialogProps) {
  return open ? <OpenConfirm {...props} /> : null;
}

function OpenConfirm({ title, children, confirmLabel, danger, failedTitle, onConfirm, onClose }: Omit<ConfirmDialogProps, 'open'>) {
  const { t } = useTranslation();
  const bodyId = useId();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const confirm = async () => {
    setBusy(true);
    setError(null);
    try {
      await onConfirm();
    } catch (e) {
      setError(e);
      setBusy(false);
      return;
    }
    onClose();
  };

  return (
    <Modal open role="alertdialog" aria-describedby={bodyId} busy={busy} onClose={onClose} title={title} className="md:max-w-sm">
      <div className="space-y-4">
        <div id={bodyId} className="break-words text-ink-2">{children}</div>
        {error !== null && <ErrorNotice title={failedTitle ?? t('errors.action')} error={error} />}
        <ModalFooter>
          <Button variant="secondary" disabled={busy} onClick={onClose} data-autofocus={danger || undefined}>{t('common.cancel')}</Button>
          <Button variant={danger ? 'danger' : 'primary'} loading={busy} onClick={confirm} data-autofocus={!danger || undefined}>{confirmLabel}</Button>
        </ModalFooter>
      </div>
    </Modal>
  );
}
