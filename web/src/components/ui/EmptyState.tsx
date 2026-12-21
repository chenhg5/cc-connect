import { InboxIcon } from 'lucide-react';
import type { ElementType } from 'react';

interface EmptyStateProps {
  message: string;
  icon?: ElementType<{ size?: number; strokeWidth?: number; className?: string }>;
}

export function EmptyState({ message, icon: Icon = InboxIcon }: EmptyStateProps) {
  return (
    <div className="flex flex-col items-center justify-center py-16 text-ink-3">
      <Icon size={22} className="mb-2" />
      <p className="text-sm text-ink-2">{message}</p>
    </div>
  );
}
