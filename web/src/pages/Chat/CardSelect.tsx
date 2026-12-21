import { useState } from 'react';
import { Select } from '@/components/ui';

interface CardSelectProps {
  element: { init_value?: string; placeholder?: string; options?: { text: string; value: string }[] };
  onAction?: (value: string) => void;
}

/** The dropdown of a card sent by the agent. Choosing an option runs its action. */
export default function CardSelect({ element, onAction }: CardSelectProps) {
  const [value, setValue] = useState(element.init_value ?? '');
  const options = (element.options ?? []).map((o) => ({ value: o.value, label: o.text }));
  const placeholder = element.placeholder || options[0]?.label;
  return (
    <Select
      aria-label={placeholder}
      placeholder={placeholder}
      value={value}
      options={options}
      onChange={(next) => {
        setValue(next);
        onAction?.(next);
      }}
    />
  );
}
