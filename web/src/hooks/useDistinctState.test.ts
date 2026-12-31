import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { reuseUnchangedMessages } from "../lib/reuseUnchanged";
import { useDistinctState } from "./useDistinctState";

// A render count alone can't catch the leak: even a no-render dispatch
// can leave the update in React's pending queue.
const dispatch = vi.hoisted(() => vi.fn());
vi.mock("react", async (importOriginal) => {
  const react = await importOriginal<typeof import("react")>();
  return {
    ...react,
    useState<T>(initial: T) {
      const [state, set] = react.useState(initial);
      return [state, (value: T) => { dispatch(value); set(value); }];
    },
  };
});

it("never dispatches unchanged poll results, including hasMore=false", () => {
  const initial = [{ id: "a", content: "old" }];
  const { result } = renderHook(() => ({
    messages: useDistinctState(initial),
    more: useDistinctState<boolean>(false),
  }));
  dispatch.mockClear();
  act(() => {
    for (let i = 0; i < 100; i++) {
      const page = [{ ...initial[0] }];
      result.current.messages[1]((prev) => reuseUnchangedMessages(prev, page));
      result.current.more[1](false);
    }
  });
  expect(dispatch).not.toHaveBeenCalled();
  const edited = [{ id: "a", content: "edited" }];
  act(() => result.current.messages[1]((prev) => reuseUnchangedMessages(prev, edited)));
  expect(dispatch).toHaveBeenCalledExactlyOnceWith(edited);
  expect(result.current.messages[0]).toEqual(edited);
});

it("composes batched writes and resets without stale or duplicate messages", () => {
  const { result } = renderHook(() => useDistinctState<string[]>(["old"]));
  const set = result.current[1];
  act(() => {
    set([]);
    set((prev) => [...prev, "sent"]);
    set((prev) => ["older", ...prev]);
    set((prev) => prev);
  });
  expect(result.current[0]).toEqual(["older", "sent"]);
  expect(result.current[1]).toBe(set);
});
