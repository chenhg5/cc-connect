/** The mark of the app, as in favicon.svg. */
export default function Logo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <rect width="32" height="32" rx="9" className="fill-accent" />
      <path d="M8 16c0-4.4 3.6-8 8-8s8 3.6 8 8-3.6 8-8 8" strokeWidth="2.75" strokeLinecap="round" className="stroke-accent-on" />
      <circle cx="16" cy="16" r="3" className="fill-accent-on" />
    </svg>
  );
}
