import { useCallback, useRef, useState, type SetStateAction } from "react";

/**
 * For polled chat state only. React can queue a functional update even when
 * it eagerly returns the same state. On an idle chat those queued closures
 * retain a whole response per tick until the next render.
 *
 * Resolve updates synchronously and only dispatch changed values. Track the
 * latest write (not the latest render) so a poll, send and pagination can
 * compose before React commits. All writes must go through this setter.
 */
export function useDistinctState<T extends unknown[] | boolean>(initial: T) {
  const [value, commit] = useState(initial);
  const latest = useRef(initial);
  const setValue = useCallback((action: SetStateAction<T>) => {
    const next = typeof action === "function" ? action(latest.current) : action;
    if (Object.is(next, latest.current)) return;
    latest.current = next;
    commit(next);
  }, []);
  return [value, setValue] as const;
}
