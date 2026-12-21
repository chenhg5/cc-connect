import { useEffect, useRef } from 'react';
import { CheckCircleIcon, XIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { useToastStore } from '@/store/toast';
import { ErrorNotice } from './ErrorNotice';

/** Shows short messages at the bottom of the window. Rendered once, for the whole app. */
export function Toaster() {
  const { t } = useTranslation();
  const items = useToastStore((s) => s.items);
  const dismiss = useToastStore((s) => s.dismiss);
  const ref = useRef<HTMLDivElement>(null);
  const newest = items[items.length - 1]?.id;

  // The top layer is ordered by opening time: open again for each message to stay above dialogs.
  useEffect(() => {
    const host = ref.current;
    if (!host?.showPopover) return;
    if (host.matches(':popover-open')) host.hidePopover();
    host.showPopover();
  }, [newest]);

  return (
    <div ref={ref} popover="manual" role="status" className="toaster">
      {items.map((item) => (
        <div
          key={item.id}
          className="pointer-events-auto flex w-fit max-w-full items-start gap-2 rounded-lg bg-menu py-3 pl-3 pr-2 text-sm text-ink shadow-pop animate-fade-in"
        >
          {item.error === undefined ? (
            <>
              <CheckCircleIcon size={18} className="mt-px shrink-0 text-ink-3" />
              <p className="min-w-0 break-words pr-2">{item.text}</p>
            </>
          ) : (
            <>
              <ErrorNotice title={item.text} error={item.error} className="min-w-0 flex-1" />
              <button
                type="button"
                onClick={() => dismiss(item.id)}
                aria-label={t('common.close')}
                className="-my-2 flex h-9 w-9 shrink-0 items-center justify-center rounded text-ink-3 hover:bg-hover hover:text-ink md:-my-1 md:h-7 md:w-7"
              >
                <XIcon size={16} />
              </button>
            </>
          )}
        </div>
      ))}
    </div>
  );
}
