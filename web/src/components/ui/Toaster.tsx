import { useEffect, useRef, useState } from 'react';
import { CheckCircleIcon, XIcon } from '@phosphor-icons/react';
import { useTranslation } from 'react-i18next';
import { useToastStore, type ToastItem } from '@/store/toast';
import { ErrorNotice } from './ErrorNotice';

const SHOW_MS = 5000;

/** Shows short messages at the bottom of the window. Rendered once, for the whole app. */
export function Toaster() {
  const items = useToastStore((s) => s.items);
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
      {items.map((item) => <Toast key={item.id} item={item} />)}
    </div>
  );
}

function Toast({ item }: { item: ToastItem }) {
  const { t } = useTranslation();
  const dismiss = useToastStore((s) => s.dismiss);
  const [hovered, setHovered] = useState(false);
  const [focused, setFocused] = useState(false);
  // It doesn't disappear from under the mouse or while its button has the focus.
  const expires = item.error === undefined && !hovered && !focused;

  useEffect(() => {
    if (!expires) return;
    const timer = setTimeout(() => dismiss(item.id), SHOW_MS);
    return () => clearTimeout(timer);
  }, [expires, dismiss, item.id]);

  return (
    <div
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
      onFocus={() => setFocused(true)}
      onBlur={() => setFocused(false)}
      className="pointer-events-auto flex w-fit max-w-full items-start gap-2 rounded-lg bg-menu py-3 pl-3 pr-2 text-sm text-ink shadow-pop animate-toast"
    >
      {item.error === undefined ? (
        <>
          <CheckCircleIcon size={18} className="mt-px shrink-0 text-ink-3" />
          <p className="min-w-0 break-words">{item.text}</p>
        </>
      ) : (
        <ErrorNotice title={item.text} error={item.error} className="min-w-0 flex-1" />
      )}
      <button
        type="button"
        onClick={() => dismiss(item.id)}
        aria-label={t('common.close')}
        className="relative -my-2 flex h-9 w-9 shrink-0 items-center justify-center rounded text-ink-3 hover:bg-hover hover:text-ink after:absolute after:-inset-1 md:-my-1 md:h-7 md:w-7 md:after:hidden"
      >
        <XIcon size={16} />
      </button>
    </div>
  );
}
