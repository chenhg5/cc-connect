import { useEffect, useId, useLayoutEffect, useRef } from 'react';
import type { MouseEvent, PointerEvent, ReactNode, SyntheticEvent } from 'react';
import { XIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';

interface ModalProps {
  open: boolean;
  onClose: () => void;
  title: string;
  children: ReactNode;
  /** Something is being saved: nothing closes the dialog until that has finished. */
  busy?: boolean;
  role?: 'dialog' | 'alertdialog';
  'aria-describedby'?: string;
  className?: string;
}

/**
 * A dialog in the middle of the window, or a sheet at the bottom of a phone. Long content scrolls between the title
 * and the `ModalFooter`. The browser keeps the focus inside and gives it back to the opening button afterwards.
 */
export function Modal({ open, ...props }: ModalProps) {
  return open ? <OpenModal {...props} /> : null;
}

const firstField = 'input:not(:disabled), textarea:not(:disabled), [role="combobox"]:not(:disabled)';

/** Starts in the first field, except on touch screens, where that would bring up the keyboard. */
function focusStart(dialog: HTMLElement) {
  const target = dialog.querySelector<HTMLElement>('[data-autofocus]:not(:disabled)')
    ?? (matchMedia('(pointer: fine)').matches ? dialog.querySelector<HTMLElement>(firstField) : null);
  (target ?? dialog).focus();
}

function OpenModal({ onClose, title, children, busy = false, role, className, ...props }: Omit<ModalProps, 'open'>) {
  const { t } = useTranslation();
  const titleId = useId();
  const ref = useRef<HTMLDialogElement>(null);
  const typed = useRef(false);
  const pressedBackdrop = useRef(false);

  // A layout effect, so that closing gives the focus back before React removes the dialog.
  useLayoutEffect(() => {
    const dialog = ref.current;
    if (!dialog) return;
    dialog.showModal();
    focusStart(dialog);
    return () => dialog.close();
  }, []);

  // The next step of a form replaces the button that had the focus.
  useEffect(() => {
    const dialog = ref.current;
    if (dialog?.open && document.activeElement === document.body) focusStart(dialog);
  });

  const requestClose = () => { if (!busy) onClose(); };

  const onCancel = (e: SyntheticEvent) => {
    if (e.target !== ref.current) return;
    e.preventDefault();
    requestClose();
  };

  // Browsers let a second Escape close the dialog whatever the page says. Open it again if it has to stay.
  const onNativeClose = (e: SyntheticEvent) => {
    if (e.target !== ref.current || ref.current.open) return;
    requestClose();
    setTimeout(() => {
      const dialog = ref.current;
      if (dialog && !dialog.open) dialog.showModal();
    });
  };

  const onPointerDown = (e: PointerEvent) => {
    // A press outside an open dropdown only closes the dropdown.
    pressedBackdrop.current = e.target === ref.current && !ref.current?.querySelector(':popover-open');
  };

  const onClick = (e: MouseEvent) => {
    // Both ends of the click must be outside, and typed text isn't thrown away by a stray click.
    if (e.target === ref.current && pressedBackdrop.current && !typed.current) requestClose();
  };

  return (
    <dialog
      ref={ref}
      role={role}
      tabIndex={-1}
      aria-labelledby={titleId}
      aria-describedby={props['aria-describedby']}
      onCancel={onCancel}
      onClose={onNativeClose}
      onPointerDown={onPointerDown}
      onClick={onClick}
      onInput={() => { typed.current = true; }}
      className={cn('modal bg-menu text-sm text-ink shadow-pop outline-none', className)}
    >
      <div className="flex min-h-0 w-full flex-col">
        <div className="flex h-14 shrink-0 items-center justify-between gap-2 pl-4 pr-2 md:h-12 md:pl-5 md:pr-3">
          <h2 id={titleId} className="min-w-0 truncate text-base font-semibold text-ink">{title}</h2>
          <button
            type="button"
            onClick={requestClose}
            disabled={busy}
            aria-label={t('common.close')}
            className="flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-ink-3 hover:bg-hover hover:text-ink disabled:opacity-45 md:h-7 md:w-7"
          >
            <XIcon size={18} />
          </button>
        </div>
        <div className="modal-body min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 pt-1 md:px-5">
          {children}
        </div>
      </div>
    </dialog>
  );
}

/** The buttons of a dialog. They stay in view while the content scrolls. Has to come last. */
export function ModalFooter({ children, className }: { children: ReactNode; className?: string }) {
  return <div className={cn('modal-footer', className)}>{children}</div>;
}
