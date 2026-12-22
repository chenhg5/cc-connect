import { cn } from '@/lib/utils';
import type { ButtonHTMLAttributes, ReactNode, Ref } from 'react';

interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  /** `primary` is for the one main action of a page or dialog; everything else is `secondary`. */
  variant?: 'primary' | 'secondary' | 'danger';
  /** `sm` is for buttons in a row or beside the title of a section. */
  size?: 'sm' | 'md';
  /** Words only. An action that is just an icon is an `IconButton`. */
  children: ReactNode;
  loading?: boolean;
}

const quiet = 'border-control-line bg-control hover:bg-group active:bg-gray-200 dark:hover:bg-gray-700/70 dark:active:bg-gray-700';
const variants = {
  primary: 'border-transparent bg-accent text-accent-on hover:bg-accent-dim active:bg-accent-press',
  secondary: `${quiet} text-ink`,
  danger: `${quiet} text-bad`,
};

const sizes = {
  // On phones an area of 44px takes the tap.
  sm: 'h-9 min-w-11 px-3 text-sm after:absolute after:-inset-x-px after:-inset-y-[5px] md:h-7 md:min-w-0 md:px-2.5 md:text-ui md:after:hidden',
  md: 'h-11 px-4 text-base md:h-8 md:px-3 md:text-ui',
};

/** For a link that looks like a button. */
export const buttonClass = (variant: keyof typeof variants, size: keyof typeof sizes, className?: string) => cn(
  'relative inline-flex shrink-0 items-center justify-center whitespace-nowrap rounded-md border font-medium',
  'transition-[color,background-color,border-color,transform] duration-100 active:scale-[0.97] disabled:pointer-events-none disabled:opacity-45',
  variants[variant],
  sizes[size],
  className,
);

export function Spinner() {
  return <span aria-hidden="true" className="h-3.5 w-3.5 shrink-0 animate-spin rounded-full border-[1.5px] border-current border-r-transparent" />;
}

export function Button({ variant = 'primary', size = 'md', type = 'button', className, children, loading, disabled, ...props }: ButtonProps) {
  return (
    <button
      type={type}
      className={buttonClass(variant, size, className)}
      disabled={disabled || loading}
      aria-busy={loading || undefined}
      {...props}
    >
      {/* The spinner takes the place of the words, so that the button keeps its width. */}
      {loading && <span className="absolute inset-0 flex items-center justify-center"><Spinner /></span>}
      <span className={cn(loading && 'opacity-0')}>{children}</span>
    </button>
  );
}

interface IconButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  /** What it does, for screen readers and as a tooltip. */
  label: string;
  size?: 'sm' | 'md';
  children: ReactNode;
  ref?: Ref<HTMLButtonElement>;
}

/** A square button with only an icon, as high as the buttons beside it. */
export function IconButton({ label, size = 'md', className, children, ...props }: IconButtonProps) {
  return (
    <button
      type="button"
      aria-label={label}
      title={label}
      className={cn(
        'flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-ink-2 transition-colors duration-100',
        'hover:bg-hover hover:text-ink active:bg-press disabled:pointer-events-none disabled:opacity-45',
        size === 'sm' ? 'md:h-7 md:w-7' : 'md:h-8 md:w-8',
        className,
      )}
      {...props}
    >
      {children}
    </button>
  );
}
