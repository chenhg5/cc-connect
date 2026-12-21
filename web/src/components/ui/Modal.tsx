import { cn } from '@/lib/utils';
import { XIcon } from '@phosphor-icons/react';
import { createPortal } from 'react-dom';
import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';

interface ModalProps {
  open: boolean;
  onClose: () => void;
  title: string;
  children: ReactNode;
  className?: string;
}

export function Modal({ open, onClose, title, children, className }: ModalProps) {
  const { t } = useTranslation();
  if (!open) return null;
  return createPortal(
    <div className="fixed inset-0 z-[9999] flex items-center justify-center p-4">
      <div
        className="absolute inset-0 bg-scrim"
        onClick={onClose}
        role="presentation"
      />
      <div
        className={cn(
          'relative w-full max-w-lg rounded-2xl bg-menu p-5 shadow-pop animate-fade-in',
          className
        )}
      >
        <div className="flex items-center justify-between mb-4">
          <h2 className="text-base font-semibold text-ink">{title}</h2>
          <button
            type="button"
            onClick={onClose}
            className={cn(
              'p-1 rounded-lg transition-colors duration-200',
              'text-gray-400 hover:bg-gray-100/90 dark:hover:bg-white/[0.08]'
            )}
            aria-label={t('common.close')}
          >
            <XIcon size={18} />
          </button>
        </div>
        {children}
      </div>
    </div>,
    document.body
  );
}
