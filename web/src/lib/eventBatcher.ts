import { flushSync } from "react-dom";

const MIN_INTERVAL_MS = 50;
const MAX_INTERVAL_MS = 1000;
/** Idle time left between flushes, as a multiple of what a flush costs. */
const IDLE_RATIO = 3;

export interface EventBatcher<T> {
  push(event: T): void;
  /** Apply everything buffered now. */
  flush(): void;
  /** Drop everything buffered. */
  discard(): void;
}

/**
 * Applies events in order but renders them in batches.
 *
 * A render of the streaming reply costs in proportion to its length, so one
 * per event is quadratic over a turn. Reconnecting replays the whole turn at
 * once, thousands of events for a long one, which can exhaust a phone. The
 * interval stretches with the measured cost of a render, so a long reply
 * updates less often instead of taking over the main thread.
 *
 * Timers rather than requestAnimationFrame: a hidden tab runs no frames, and
 * the buffer would grow until it is shown again.
 */
export function createEventBatcher<T>(apply: (event: T) => void): EventBatcher<T> {
  let buffer: T[] = [];
  let timer: ReturnType<typeof setTimeout> | null = null;
  let nextAt = 0;

  const clearTimer = () => {
    if (timer !== null) clearTimeout(timer);
    timer = null;
  };

  const flush = () => {
    clearTimer();
    if (buffer.length === 0) return;
    const events = buffer;
    buffer = [];
    const start = performance.now();
    try {
      // Synchronous so that the time measured includes the render.
      flushSync(() => {
        for (const event of events) {
          try {
            apply(event);
          } catch {
            // One bad event must not take the rest of the batch with it.
          }
        }
      });
    } finally {
      const end = performance.now();
      const interval = Math.min(Math.max((end - start) * IDLE_RATIO, MIN_INTERVAL_MS), MAX_INTERVAL_MS);
      nextAt = end + interval;
    }
  };

  return {
    push(event) {
      buffer.push(event);
      if (timer === null) timer = setTimeout(flush, Math.max(0, nextAt - performance.now()));
    },
    flush,
    discard() {
      clearTimer();
      buffer = [];
    },
  };
}
