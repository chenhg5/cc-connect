import { cn } from '@/lib/utils';
import type { ButtonHTMLAttributes, ReactNode } from 'react';

interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: 'primary' | 'secondary' | 'danger' | 'ghost';
  /** `sm` is for buttons inside a row; `lg` has the same height as `md` with more room at the sides. */
  size?: 'sm' | 'md' | 'lg';
  children: ReactNode;
  loading?: boolean;
}

const variants = {
  primary: 'border-transparent bg-accent text-accent-on hover:bg-accent-dim active:bg-accent-press',
  secondary: 'border-control-line bg-control text-ink hover:bg-group active:bg-gray-200 dark:hover:bg-gray-700/70 dark:active:bg-gray-700',
  danger: 'border-control-line bg-control text-bad hover:bg-group active:bg-gray-200 dark:hover:bg-gray-700/70 dark:active:bg-gray-700',
  ghost: 'border-transparent text-ink-2 hover:bg-hover hover:text-ink active:bg-press',
};

const sizes = {
  sm: 'h-9 px-3 text-sm md:h-7 md:px-2.5 md:text-ui',
  md: 'h-11 px-4 text-base md:h-8 md:px-3 md:text-ui',
  lg: 'h-11 px-5 text-base md:h-8 md:px-4 md:text-ui',
};

/** For a link that looks like a button. */
export const buttonClass = (variant: keyof typeof variants, size: keyof typeof sizes, className?: string) => cn(
  'inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-md border font-medium',
  'transition-[color,background-color,border-color,transform] duration-100 active:scale-[0.97] disabled:pointer-events-none disabled:opacity-45',
  variants[variant],
  sizes[size],
  className,
);

export function Button({
  variant = 'primary',
  size = 'md',
  type = 'button',
  className,
  children,
  loading,
  disabled,
  ...props
}: ButtonProps) {
  return (
    <button
      type={type}
      className={buttonClass(variant, size, className)}
      disabled={disabled || loading}
      aria-busy={loading || undefined}
      {...props}
    >
      {loading && (
        <span
          aria-hidden="true"
          className="h-4 w-4 animate-spin rounded-full border-2 border-current border-r-transparent"
        />
      )}
      {children}
    </button>
  );
}
