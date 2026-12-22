import { useTranslation } from 'react-i18next';
import { Input, Select, TimePicker } from '@/components/ui';
import { labelClass } from '@/components/ui/Input';
import { buildCron, describeCron, weekdayNames, type Schedule } from '@/lib/schedule';
import { cn } from '@/lib/utils';

type Kind = Schedule['kind'];

const KINDS: Kind[] = ['daily', 'weekdays', 'weekly', 'monthly', 'hours', 'minutes', 'custom'];
// Steps that fit evenly into an hour or a day.
const EVERY = { minutes: [1, 2, 5, 10, 15, 20, 30], hours: [1, 2, 3, 4, 6, 8, 12] };
const DAYS_OF_MONTH = Array.from({ length: 31 }, (_, i) => String(i + 1));

/** The same schedule as another kind. The time stays, and a cron expression starts from the current one. */
function as(kind: Kind, from: Schedule): Schedule {
  const time = 'time' in from ? from.time : '09:00';
  switch (kind) {
    case 'minutes': return { kind, every: 15 };
    case 'hours': return { kind, every: 1 };
    case 'weekly': return { kind, days: [1], time };
    case 'monthly': return { kind, day: 1, time };
    case 'custom': return { kind, expr: buildCron(from) };
    default: return { kind, time };
  }
}

interface Props {
  value: Schedule;
  onChange: (value: Schedule) => void;
  error?: string;
}

/** When a job runs: a kind of schedule with the few fields it needs, and the result in words below. */
export default function SchedulePicker({ value, onChange, error }: Props) {
  const { t, i18n } = useTranslation();
  const expr = buildCron(value);
  const words = describeCron(expr, t, i18n.language);

  return (
    <fieldset>
      <legend className={cn(labelClass, 'mb-1.5')}>{t('cron.when')}</legend>
      <div className="space-y-2">
        <div className="grid gap-2 sm:grid-cols-2">
          <Select
            aria-label={t('cron.schedule')}
            value={value.kind}
            onChange={(kind) => onChange(as(kind as Kind, value))}
            options={KINDS.map((kind) => ({ value: kind, label: t(`cron.kinds.${kind}`) }))}
          />
          {(value.kind === 'minutes' || value.kind === 'hours') && (
            <Select
              aria-label={t('cron.interval')}
              value={String(value.every)}
              onChange={(every) => onChange({ ...value, every: Number(every) })}
              options={[...new Set([...EVERY[value.kind], value.every])].sort((a, b) => a - b).map((every) => ({
                value: String(every),
                label: describeCron(buildCron({ kind: value.kind, every }), t, i18n.language),
              }))}
            />
          )}
          {value.kind === 'monthly' && (
            <Select
              aria-label={t('cron.dayOfMonth')}
              value={String(value.day)}
              onChange={(day) => onChange({ ...value, day: Number(day) })}
              options={DAYS_OF_MONTH.map((day) => ({ value: day, label: t('cron.onDay', { day }) }))}
            />
          )}
          {'time' in value && (
            <TimePicker aria-label={t('cron.time')} value={value.time} onChange={(time) => onChange({ ...value, time })} />
          )}
          {value.kind === 'custom' && (
            <Input
              aria-label={t('cron.expression')}
              aria-describedby="schedule-note"
              aria-invalid={error ? true : undefined}
              value={value.expr}
              onChange={(e) => onChange({ kind: 'custom', expr: e.target.value })}
              placeholder="0 9 * * 1-5"
              autoComplete="off"
              spellCheck={false}
              className="font-mono"
            />
          )}
        </div>
        {value.kind === 'weekly' && (
          <div role="group" aria-label={t('cron.days')} className="flex gap-1">
            {weekdayNames(i18n.language, 'short').map(({ day, name }) => {
              const on = value.days.includes(day);
              return (
                <button
                  key={day}
                  type="button"
                  aria-pressed={on}
                  // One day has to stay.
                  aria-disabled={on && value.days.length === 1}
                  onClick={() => {
                    const days = on ? value.days.filter((d) => d !== day) : [...value.days, day].sort((a, b) => a - b);
                    if (days.length > 0) onChange({ ...value, days });
                  }}
                  className={cn(
                    'h-11 min-w-0 flex-1 truncate rounded-md border text-ui font-medium transition-colors duration-100 md:h-8',
                    on ? 'border-accent bg-accent text-accent-on' : 'border-control-line bg-control text-ink-2 hover:border-ink-3 hover:text-ink',
                  )}
                >
                  {name}
                </button>
              );
            })}
          </div>
        )}
        <p id="schedule-note" className={cn('text-sm md:text-ui', error ? 'text-bad' : 'text-ink-2')}>
          {error ?? (value.kind === 'custom' && words === value.expr.trim() ? t('cron.expressionHint') : t('cron.serverTime', { schedule: words }))}
          {value.kind === 'monthly' && value.day > 28 && ` ${t('cron.shortMonths')}`}
        </p>
      </div>
    </fieldset>
  );
}
