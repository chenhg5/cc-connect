import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { WarningCircleIcon } from '@phosphor-icons/react';
import { ErrorDetails } from '@/components/ui';
import { shortTime } from '@/lib/shortTime';

interface ProblemProps {
  title: string;
  hint?: string;
  error?: unknown;
  time?: string;
  action?: ReactNode;
}

/** A row of a `List` that says what doesn't work. The original error stays behind Details. */
export default function Problem({ title, hint, error, time, action }: ProblemProps) {
  const { i18n } = useTranslation();
  return (
    <li className="flex flex-wrap items-start gap-x-3 gap-y-2 px-4 py-3">
      <WarningCircleIcon size={18} className="mt-px shrink-0 text-bad" />
      <div className="min-w-0 flex-1">
        <p className="break-words font-medium">{title}</p>
        {hint && <p className="text-ui text-ink-2">{hint}</p>}
        <ErrorDetails error={error} />
      </div>
      {/* On a phone, on its own line under the text. */}
      {action && <div className="max-md:order-last max-md:w-full max-md:pl-[30px]">{action}</div>}
      {time && <time dateTime={time} className="shrink-0 text-ui leading-5 text-ink-3 md:leading-7">{shortTime(time, i18n.language)}</time>}
    </li>
  );
}
