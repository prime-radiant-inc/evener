import { type MutableRefObject, useCallback, useEffect, useRef, useState } from "react";
import { connectionStore } from "../../../../stores/connection";
import { RETRY_DELAYS_MS } from "./providerConnectionModel";

export function useRetryScheduler(active: MutableRefObject<boolean>, operation: MutableRefObject<number>) {
  // One retry timer owned by this flow. The attempt count paces it; both are
  // cleared whenever the flow leaves, its target moves, or the outcome is
  // terminal.
  const retryTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const retryAttempt = useRef(0);
  // Mirrors whether retryTimer is armed, for presentation only: a ref change
  // does not re-render. Cleared whenever the timer is cleared or fires.
  const [retryScheduled, setRetryScheduled] = useState(false);
  const retryRunRef = useRef<((token: number, expectedSource?: string) => Promise<void>) | null>(null);

  const clearRetry = useCallback(() => {
    if (retryTimer.current !== null) {
      clearTimeout(retryTimer.current);
      retryTimer.current = null;
    }
    setRetryScheduled(false);
  }, []);

  const resetAttempt = useCallback(() => {
    retryAttempt.current = 0;
  }, []);

  const resetRetry = useCallback(() => {
    clearRetry();
    retryAttempt.current = 0;
  }, [clearRetry]);

  const isArmed = useCallback(() => retryTimer.current !== null, []);

  useEffect(() => () => clearRetry(), [clearRetry]);

  const scheduleRetryRef = useRef<(expectedSource?: string) => void>(() => {});
  const scheduleRetry = useCallback(
    (expectedSource?: string) => {
      if (!active.current) return;
      clearRetry();
      const delay = RETRY_DELAYS_MS[Math.min(retryAttempt.current, RETRY_DELAYS_MS.length - 1)] ?? 15000;
      retryAttempt.current += 1;
      setRetryScheduled(true);
      retryTimer.current = setTimeout(() => {
        retryTimer.current = null;
        setRetryScheduled(false);
        if (!active.current) return;
        // A retry that comes due during a reconnect waits for the recovered
        // connection instead of spending its attempt on a request that cannot
        // land; transport recovery is what re-anchors the next read.
        if (connectionStore.getState().state !== "ready") {
          scheduleRetryRef.current(expectedSource);
          return;
        }
        // Every earlier attempt is obsolete, so the retry starts a fresh
        // operation and re-reads the listing before it contacts the provider.
        const next = ++operation.current;
        void retryRunRef.current?.(next, expectedSource);
      }, delay);
    },
    [active, clearRetry, operation],
  );
  scheduleRetryRef.current = scheduleRetry;

  return {
    retryScheduled,
    retryRunRef,
    clearRetry,
    resetAttempt,
    resetRetry,
    isArmed,
    scheduleRetry,
  };
}
