import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { AttentionToast } from "./AttentionToast";
import { setLocale } from "../../lib/i18n";

const mocks = vi.hoisted(() => ({ get: vi.fn(), clear: vi.fn() }));

vi.mock("../../lib/agentApi", () => ({
  agentApi: { getAttention: mocks.get, clearAttention: mocks.clear },
}));

const page = (reason: string, at: number) => ({ attention: true, reason, at, cleared: false });
const none = { attention: false, cleared: true };
const flush = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms));
const dismiss = () => fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));

describe("AttentionToast", () => {
  beforeAll(() => setLocale("en"));
  beforeEach(() => {
    vi.useFakeTimers();
    mocks.get.mockResolvedValue(page("look here", 1000));
    mocks.clear.mockResolvedValue(none);
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.resetAllMocks();
  });

  it("stays up until dismissed and clears only the page it shows", async () => {
    render(<AttentionToast agentId="ag_a" />);
    await flush();
    await flush(20000);
    expect(screen.getByText("look here")).toBeInTheDocument();
    expect(mocks.clear).not.toHaveBeenCalled();

    dismiss();
    await flush();
    expect(mocks.clear).toHaveBeenCalledExactlyOnceWith("ag_a", 1000);
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("shows a page raised while the chat is open, and drops a retracted one", async () => {
    mocks.get.mockResolvedValue(none);
    render(<AttentionToast agentId="ag_a" />);
    await flush();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    mocks.get.mockResolvedValue(page("now", 2000));
    await flush(5000);
    expect(screen.getByText("now")).toBeInTheDocument();
    mocks.get.mockResolvedValue(none);
    await flush(5000);
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("switches to a newer page when the dismissed one was outdated", async () => {
    mocks.clear.mockResolvedValue(page("newer", 2000));
    render(<AttentionToast agentId="ag_a" />);
    await flush();
    dismiss();
    await flush();
    expect(screen.getByText("newer")).toBeInTheDocument();
  });

  it("ignores a poll that was in flight during the dismiss", async () => {
    render(<AttentionToast agentId="ag_a" />);
    await flush();
    let resolvePoll: (v: unknown) => void = () => {};
    mocks.get.mockReturnValueOnce(new Promise((r) => (resolvePoll = r)));
    await flush(5000);
    dismiss();
    await flush();
    resolvePoll(page("look here", 1000));
    await flush();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("keeps the page and says so when the dismiss fails", async () => {
    mocks.clear.mockRejectedValue(new Error("offline"));
    render(<AttentionToast agentId="ag_a" />);
    await flush();
    dismiss();
    await flush();
    expect(screen.getByText("look here")).toBeInTheDocument();
    expect(screen.getByText("Could not dismiss the call")).toBeInTheDocument();
  });
});
