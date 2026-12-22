import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { onRefresh } from '@/lib/refresh';
import { toastError } from '@/store/toast';

type Load<T> = (signal: AbortSignal) => Promise<T>;

interface Loaded<T> {
  load: Load<T>;
  data?: T;
  error?: unknown;
  stale?: boolean;
}

/**
 * Loads what a page shows: at first, when `load` changes, on `reload` and when Refresh is pressed.
 * Wrap `load` in `useCallback`; what an older `load` returned is never shown for a newer one.
 * The signal is for the requests: they are cancelled when their answer is no longer needed.
 *
 * - `data` is undefined until the first success, and then stays on screen while it is loaded again.
 * - `error` is only set while there is no data. A later failure keeps the data and shows a short message.
 * - `stale` is set from such a failure until the next success. Show a `StaleNotice` beside the data.
 * - `reload` answers whether new data has arrived.
 * - With `enabled` off nothing is loaded until it is switched on.
 */
export function useLoad<T>(load: Load<T>, enabled = true) {
  const { t } = useTranslation();
  const [state, setState] = useState<Loaded<T>>({ load });
  const current: Loaded<T> = state.load === load ? state : { load };
  const running = useRef<AbortController | null>(null);
  // Whether a load was cancelled that has to be made up for once this is enabled again.
  const missed = useRef(false);
  // For use after waiting, and so that a new language doesn't load everything again.
  const now = useRef({ hasData: false, t });
  now.current = { hasData: current.data !== undefined, t };

  const reload = useCallback(async (): Promise<boolean> => {
    running.current?.abort();
    running.current = null;
    // Forgets the old data or error; it is loaded again when it is needed.
    if (!enabled || !now.current.hasData) setState({ load });
    if (!enabled) return false;
    const run = new AbortController();
    running.current = run;
    missed.current = false;
    try {
      const data = await load(run.signal);
      if (run.signal.aborted) return false;
      setState({ load, data });
      return true;
    } catch (error) {
      if (run.signal.aborted) return false;
      if (now.current.hasData) {
        setState((old) => ({ ...old, stale: true }));
        toastError(now.current.t('errors.loadTitle'), error);
      } else {
        setState({ load, error });
      }
      return false;
    } finally {
      if (running.current === run) running.current = null;
    }
  }, [load, enabled]);

  useEffect(() => {
    if (enabled && (!now.current.hasData || missed.current)) reload();
    return () => {
      if (!running.current) return;
      running.current.abort();
      missed.current = true;
    };
  }, [reload, enabled]);

  useEffect(() => onRefresh(reload), [reload]);

  return { data: current.data, error: current.error, stale: current.stale ?? false, reload };
}
