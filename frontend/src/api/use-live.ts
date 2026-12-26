import { useCallback, useEffect, useRef, useState } from 'react';

export interface Live<T> {
  /** The last answer, kept while a later check fails. */
  data: T | null;
  /** When `data` arrived. */
  checkedAt: Date | null;
  /** Set while the latest check failed. */
  error: Error | null;
}

/*
 * Reads now and then every `intervalMs` while the tab is visible, and again
 * when it becomes visible. A failed check keeps the last answer and says so
 * through `error`, so a page can never pass off old data as current.
 */
export function useLive<T>(fetcher: () => Promise<T>, intervalMs: number): Live<T> {
  const [live, setLive] = useState<Live<T>>({ data: null, checkedAt: null, error: null });
  const latest = useRef(fetcher);
  useEffect(() => {
    latest.current = fetcher;
  });
  const mounted = useRef(true);
  const busy = useRef(false);

  const check = useCallback(async () => {
    if (busy.current) return;
    busy.current = true;
    try {
      const data = await latest.current();
      if (mounted.current) setLive({ data, checkedAt: new Date(), error: null });
    } catch (err) {
      const error = err instanceof Error ? err : new Error(String(err));
      if (mounted.current) setLive((prev) => ({ ...prev, error }));
    } finally {
      busy.current = false;
    }
  }, []);

  useEffect(() => {
    mounted.current = true;
    void check();
    const whenVisible = () => {
      if (document.visibilityState === 'visible') void check();
    };
    const timer = setInterval(whenVisible, intervalMs);
    document.addEventListener('visibilitychange', whenVisible);
    return () => {
      mounted.current = false;
      clearInterval(timer);
      document.removeEventListener('visibilitychange', whenVisible);
    };
  }, [check, intervalMs]);

  return live;
}
