import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toastError } from '@/store/toast';

interface Loaded<T> {
  load: () => Promise<T>;
  data?: T;
  error?: unknown;
}

/**
 * Loads what a page shows: at first, when `load` changes, on `reload` and when the header's Refresh is pressed.
 * Wrap `load` in `useCallback`; what an older `load` returned is never shown for a newer one.
 *
 * - `data` is undefined until the first success, and then stays on screen while it is loaded again.
 * - `error` is only set while there is no data. A later failure keeps the data and shows a short message.
 * - With `enabled` off nothing is loaded until it is switched on.
 */
export function useLoad<T>(load: () => Promise<T>, enabled = true) {
  const { t } = useTranslation();
  const [state, setState] = useState<Loaded<T>>({ load });
  const current: Loaded<T> = state.load === load ? state : { load };
  const latestRun = useRef(0);
  // For use after waiting, and so that a new language doesn't load everything again.
  const now = useRef({ hasData: false, t });
  now.current = { hasData: current.data !== undefined, t };

  const reload = useCallback(async () => {
    const run = ++latestRun.current;
    // Forgets the old data or error; it is loaded again when it is needed.
    if (!enabled || !now.current.hasData) setState({ load });
    if (!enabled) return;
    try {
      const data = await load();
      if (run === latestRun.current) setState({ load, data });
    } catch (error) {
      if (run !== latestRun.current) return;
      if (now.current.hasData) toastError(now.current.t('errors.loadTitle'), error);
      else setState({ load, error });
    }
  }, [load, enabled]);

  useEffect(() => {
    if (enabled && !now.current.hasData) reload();
    return () => { latestRun.current++; };
  }, [reload, enabled]);

  useEffect(() => {
    window.addEventListener('cc:refresh', reload);
    return () => window.removeEventListener('cc:refresh', reload);
  }, [reload]);

  return { data: current.data, error: current.error, reload };
}
