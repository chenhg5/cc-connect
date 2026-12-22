import { useState } from 'react';

/** A form over saved values: what is typed lies on top of them until it is saved or thrown away. */
export function useDraft<T extends object>(saved: T) {
  const [draft, setDraft] = useState<Partial<T>>({});
  const keys = Object.keys(draft) as (keyof T)[];
  return {
    values: { ...saved, ...draft },
    set: (fields: Partial<T>) => setDraft((old) => ({ ...old, ...fields })),
    changed: keys.some((key) => JSON.stringify(draft[key]) !== JSON.stringify(saved[key])),
    discard: () => setDraft({}),
  };
}
