import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createEventBatcher } from "./eventBatcher";

describe("createEventBatcher", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("applies the first event at once and later ones together, in order", () => {
    const seen: number[] = [];
    const b = createEventBatcher<number>((n) => seen.push(n));
    b.push(1);
    vi.advanceTimersByTime(0);
    expect(seen).toEqual([1]);

    b.push(2);
    vi.advanceTimersByTime(30);
    b.push(3);
    expect(seen).toEqual([1]);
    vi.advanceTimersByTime(20);
    expect(seen).toEqual([1, 2, 3]);
  });

  it("waits longer after an expensive batch, up to a second", () => {
    const seen: number[] = [];
    let cost = 100;
    const b = createEventBatcher<number>((n) => {
      seen.push(n);
      vi.advanceTimersByTime(cost);
    });
    b.push(1);
    vi.advanceTimersByTime(0);
    b.push(2);
    vi.advanceTimersByTime(299);
    expect(seen).toEqual([1]);
    cost = 5000;
    vi.advanceTimersByTime(1);
    expect(seen).toEqual([1, 2]);
    b.push(3);
    vi.advanceTimersByTime(999);
    expect(seen).toEqual([1, 2]);
    vi.advanceTimersByTime(1);
    expect(seen).toEqual([1, 2, 3]);
  });

  it("flushes and discards on demand", () => {
    const seen: number[] = [];
    const b = createEventBatcher<number>((n) => seen.push(n));
    b.push(1);
    b.flush();
    expect(seen).toEqual([1]);
    b.push(2);
    b.discard();
    vi.advanceTimersByTime(5000);
    expect(seen).toEqual([1]);
    b.push(3);
    vi.advanceTimersByTime(0);
    expect(seen).toEqual([1, 3]);
  });

  it("keeps going past an event that throws", () => {
    const seen: number[] = [];
    const b = createEventBatcher<number>((n) => {
      if (n === 1) throw new Error("bad event");
      seen.push(n);
    });
    b.push(1);
    b.push(2);
    vi.advanceTimersByTime(0);
    expect(seen).toEqual([2]);
  });
});
