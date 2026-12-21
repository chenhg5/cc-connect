import { cn } from '@/lib/utils';

interface BadgeProps {
  children: React.ReactNode;
  variant?: 'default' | 'success' | 'warning' | 'danger' | 'info' | 'outline';
  className?: string;
}

const variants = {
  default: 'bg-selected text-ink-2',
  success: 'bg-selected text-ink',
  warning: 'bg-warn/10 text-warn',
  danger: 'bg-bad/10 text-bad',
  info: 'bg-selected text-ink',
  outline: 'text-ink-2 ring-1 ring-inset ring-control-line',
};

export function Badge({ children, variant = 'default', className }: BadgeProps) {
  return (
    <span
      className={cn(
        'inline-flex h-5 items-center whitespace-nowrap rounded px-1.5 text-xs font-medium',
        variants[variant],
        className,
      )}
    >
      {children}
    </span>
  );
}
