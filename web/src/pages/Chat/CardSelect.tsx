import { useState } from 'react';
import { Select } from '@/components/ui';

interface CardSelectProps {
  element: { init_value?: string; placeholder?: string; options?: { text: string; value: string }[] };
  onAction?: (value: string) => void;
}

/** The dropdown of a card sent by the agent. Choosing an option runs its action. */
export default function CardSelect({ element, onAction }: CardSelectProps) {
  const options = (element.options ?? []).map((o) => ({ value: o.value, label: o.text }));
  // Like a native select: without a known first value, the first option is the chosen one and doesn't run by itself.
  const initial = options.find((o) => o.value === element.init_value) ?? options[0];
  const [value, setValue] = useState(initial?.value ?? '');
  return (
    <Select
      aria-label={element.placeholder || initial?.label}
      value={value}
      options={options}
      onChange={(next) => {
        setValue(next);
        onAction?.(next);
      }}
    />
  );
}
