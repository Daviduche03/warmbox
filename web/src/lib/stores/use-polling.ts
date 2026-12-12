import { useEffect } from "react";

const POLL_MS = 5000;
// A short burst on first paint is enough to get a line onto the charts. Holding
// this rate for the whole window (48 ticks, as it did before) meant ~50 refetches
// in the first minute, which reads as the dashboard reloading constantly.
const FAST_POLL_MS = 1500;
const FAST_TICKS = 8;

/** Steady-state interval with ±20% jitter so many open tabs don't tick in lockstep. */
function jittered(base: number): number {
	return Math.round(base * (0.8 + Math.random() * 0.4));
}

/**
 * How often the store refetches: a fast burst while the page settles, then a
 * jittered steady ~5s. The next tick is only scheduled once the previous
 * refresh completes (completion-scheduled, never overlapping), and polling
 * pauses entirely while the tab is hidden — visibilitychange resumes it with
 * an immediate tick so a returning tab is fresh without polling in the
 * background. Kept apart from the fetch itself so the cadence can be reasoned
 * about (and changed) on its own.
 */
export function usePolling(refresh: () => Promise<void>) {
  useEffect(() => {
    let cancelled = false;
    let timer: number | undefined;
    let ticks = 0;
    let running = false;

    const clearTimer = () => {
      if (timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      }
    };

    const tick = async () => {
      if (cancelled || running) return;
      // Hidden tabs don't poll at all; visibilitychange re-kicks us on return.
      if (document.hidden) return;
      running = true;
      try {
        await refresh();
      } catch {
        // refresh() handles its own errors; never let one kill the loop.
      } finally {
        running = false;
      }
      ticks += 1;
      if (cancelled || document.hidden) return;
      const delay = ticks < FAST_TICKS ? FAST_POLL_MS : jittered(POLL_MS);
      timer = window.setTimeout(() => void tick(), delay);
    };

    const onVisibilityChange = () => {
      if (document.hidden) {
        // Pause: drop any pending tick. A refresh already in flight finishes,
        // but its completion sees document.hidden and schedules nothing.
        clearTimer();
        return;
      }
      // Back visible: tick now instead of waiting out the old timer. If a
      // refresh is already running, its completion schedules the next one.
      clearTimer();
      if (!running) void tick();
    };

    document.addEventListener("visibilitychange", onVisibilityChange);
    void tick();
    return () => {
      cancelled = true;
      clearTimer();
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [refresh]);
}
