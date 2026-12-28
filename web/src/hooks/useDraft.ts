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
    /** After `sent` was saved and loaded again. What was changed in the meantime stays a change. */
    settle: (sent: T) => setDraft((old) => (
      Object.fromEntries(Object.entries(old).filter(([key, value]) => JSON.stringify(value) !== JSON.stringify(sent[key as keyof T]))) as Partial<T>
    )),
  };
}
