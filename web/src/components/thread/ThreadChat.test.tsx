import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { ThreadChat } from "./ThreadChat";

const mocks = vi.hoisted(() => ({
  threadGet: vi.fn(),
  threadMessages: vi.fn(),
  createThread: vi.fn(),
  renameThread: vi.fn(),
  archiveThread: vi.fn(),
  sendMessage: vi.fn(),
  steer: vi.fn(),
  stop: vi.fn(),
  live: vi.fn(),
  rewindToMessage: vi.fn(),
  markRead: vi.fn(),
  setThreadLastRead: vi.fn(),
  agentGet: vi.fn(),
}));

vi.mock("../../lib/agentApi", () => ({
  agentApi: { get: mocks.agentGet },
}));

vi.mock("../../lib/threadApi", () => ({
  USER_SENDER_ID: "user",
  setThreadLastRead: mocks.setThreadLastRead,
  getThreadLastRead: vi.fn(() => null),
  clearThreadLastRead: vi.fn(),
  threadApi: {
    get: mocks.threadGet,
    messages: mocks.threadMessages,
    create: mocks.createThread,
    rename: mocks.renameThread,
    archive: mocks.archiveThread,
    sendMessage: mocks.sendMessage,
    steer: mocks.steer,
    stop: mocks.stop,
    live: mocks.live,
    rewindToMessage: mocks.rewindToMessage,
    markRead: mocks.markRead,
  },
}));

vi.mock("../../lib/api", () => ({
  api: {
    upload: vi.fn(),
    files: {
      rawUrl: vi.fn((path: string) => `/raw?path=${encodeURIComponent(path)}`),
    },
  },
}));

vi.mock("../../lib/preferences", () => ({
  useEnterSends: () => [true],
}));

vi.mock("../agent/AgentAvatar", () => ({
  AgentAvatar: ({ name }: { name: string }) => <span data-testid="avatar">{name}</span>,
}));

const sampleThread = {
  id: "th_1",
  agentId: "ag_alice",
  agentName: "Alice",
  agentStatus: "online" as const,
  name: "Alice",
  sessionKey: "thread:th_1",
  createdAt: "2026-06-15T00:00:00Z",
  updatedAt: "2026-06-15T00:00:00Z",
};

function renderThread(id = "th_1") {
  const router = createMemoryRouter(
    [
      { path: "/", element: <div>Home</div> },
      { path: "/threads/new", element: <ThreadChat /> },
      { path: "/threads/:id", element: <ThreadChat /> },
    ],
    { initialEntries: [`/threads/${id}`] },
  );
  render(<RouterProvider router={router} />);
  return router;
}

function renderDraft(agentId = "ag_alice") {
  const router = createMemoryRouter(
    [
      { path: "/", element: <div>Home</div> },
      { path: "/threads/new", element: <ThreadChat /> },
      { path: "/threads/:id", element: <ThreadChat /> },
    ],
    { initialEntries: [`/threads/new?agent=${agentId}`] },
  );
  render(<RouterProvider router={router} />);
  return router;
}

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  Element.prototype.scrollTo = vi.fn() as unknown as typeof Element.prototype.scrollTo;
  mocks.threadGet.mockResolvedValue(sampleThread);
  mocks.threadMessages.mockResolvedValue({
    messages: [
      {
        id: "m1",
        agentId: "ag_alice",
        agentName: "Alice",
        content: "hello history",
        timestamp: "2026-06-15T00:00:01Z",
      },
    ],
    hasMore: false,
  });
  mocks.agentGet.mockResolvedValue({ id: "ag_alice", name: "Alice", model: "claude-sonnet-4-5" });
  mocks.createThread.mockResolvedValue({
    ...sampleThread,
    id: "th_new",
    name: "無題のスレッド",
    sessionKey: "thread:th_new",
  });
  mocks.sendMessage.mockResolvedValue({
    id: "m_new",
    agentId: "user",
    agentName: "User",
    content: "hi there",
    timestamp: "2026-06-15T00:00:05Z",
  });
  mocks.live.mockResolvedValue({ active: false });
  mocks.markRead.mockResolvedValue({ ok: true });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("ThreadChat", () => {
  it("shows Archive (not group settings) and archives on confirm", async () => {
    mocks.archiveThread.mockResolvedValue({ ok: true });
    const router = renderThread();

    const archiveBtn = await screen.findByTitle("Archive thread");
    expect(archiveBtn).toBeInTheDocument();
    expect(screen.queryByTitle("Max relay hops (empty = default 4, max 20)")).not.toBeInTheDocument();
    expect(screen.queryByTitle("Notification cooldown (seconds)")).not.toBeInTheDocument();
    expect(screen.queryByTitle(/^Style:/)).not.toBeInTheDocument();
    expect(screen.queryByTitle(/^Venue:/)).not.toBeInTheDocument();
    expect(screen.queryByTitle("Clear message history")).not.toBeInTheDocument();

    fireEvent.click(archiveBtn);
    expect(await screen.findByText("Archive “Alice”?")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Archive" }));

    await waitFor(() => expect(mocks.archiveThread).toHaveBeenCalledWith("th_1"));
    await waitFor(() => expect(router.state.location.pathname).toBe("/"));
  });

  it("marks the latest fetched message as read", async () => {
    renderThread();
    expect(await screen.findByText("hello history")).toBeInTheDocument();
    await waitFor(() => expect(mocks.setThreadLastRead).toHaveBeenCalledWith("th_1", "m1"));
  });

  it("uses thread wording in the composer placeholder", async () => {
    renderThread();
    expect(await screen.findByPlaceholderText(/Message this thread/)).toBeInTheDocument();
  });

  it("renders a token usage line under an agent reply", async () => {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "ag_alice",
          agentName: "Alice",
          content: "here you go",
          usage: { inputTokens: 1200, outputTokens: 340 },
          timestamp: "2026-06-15T00:00:01Z",
        },
      ],
      hasMore: false,
    });
    renderThread();

    expect(await screen.findByText("here you go")).toBeInTheDocument();
    expect(await screen.findByText(/1,200.*340 tokens/)).toBeInTheDocument();
  });

  it("shows a model/effort label and an interrupted chip on an agent reply", async () => {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "ag_alice",
          agentName: "Alice",
          content: "partial answer",
          model: "opus",
          effort: "high",
          interrupted: true,
          timestamp: "2026-06-15T00:00:01Z",
        },
        {
          id: "m2",
          agentId: "ag_alice",
          agentName: "Alice",
          content: "",
          model: "opus",
          interrupted: true,
          timestamp: "2026-06-15T00:00:02Z",
        },
        {
          id: "m3",
          agentId: "user",
          agentName: "User",
          content: "a user message",
          timestamp: "2026-06-15T00:00:03Z",
        },
      ],
      hasMore: false,
    });
    renderThread();

    expect(await screen.findByText("partial answer")).toBeInTheDocument();
    expect(screen.getByText("opus · high")).toBeInTheDocument();
    expect(screen.getAllByText("interrupted")).toHaveLength(2);
  });

  it("stops the in-flight turn from the composer stop button", async () => {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "user",
          agentName: "User",
          content: "hi there",
          timestamp: new Date().toISOString(),
        },
      ],
      hasMore: false,
    });
    mocks.stop.mockResolvedValue({ stopped: true });
    renderThread();

    const stopBtn = await screen.findByRole("button", { name: "Stop" });
    fireEvent.click(stopBtn);
    await waitFor(() => expect(mocks.stop).toHaveBeenCalledWith("th_1"));
  });

  it("keeps an in-flight turn pending past the former 60-minute limit", async () => {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "user",
          agentName: "User",
          content: "long-running task",
          timestamp: new Date(Date.now() - 2 * 60 * 60 * 1000).toISOString(),
        },
      ],
      hasMore: false,
    });
    mocks.live.mockResolvedValue({ active: true, status: "working" });
    renderThread();

    expect(await screen.findByRole("button", { name: "Stop" })).toBeInTheDocument();
    await waitFor(() => expect(mocks.live).toHaveBeenCalledWith("th_1"));
  });

  it("clears pending state when a live turn finishes without a reply message", async () => {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "user",
          agentName: "User",
          content: "question with an empty answer",
          timestamp: new Date().toISOString(),
        },
      ],
      hasMore: false,
    });
    mocks.live
      .mockResolvedValueOnce({ active: true, status: "working" })
      .mockResolvedValue({ active: false });
    renderThread();

    expect(await screen.findByRole("button", { name: "Stop" })).toBeInTheDocument();
    await waitFor(() => expect(mocks.live.mock.calls.length).toBeGreaterThanOrEqual(2), {
      timeout: 2500,
    });
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "Stop" })).not.toBeInTheDocument(),
    );
  });

  it("waits for two inactive polls before treating a never-observed turn as settled", async () => {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "user",
          agentName: "User",
          content: "question",
          timestamp: new Date().toISOString(),
        },
      ],
      hasMore: false,
    });
    let resolveSecond: (value: { active: boolean }) => void = () => {
      throw new Error("second live poll was not started");
    };
    mocks.live
      .mockResolvedValueOnce({ active: false })
      .mockImplementationOnce(
        () => new Promise((resolve) => {
          resolveSecond = resolve;
        }),
      )
      .mockResolvedValue({ active: false });
    renderThread();

    const stopButton = await screen.findByRole("button", { name: "Stop" });
    await waitFor(() => expect(mocks.live.mock.calls.length).toBeGreaterThanOrEqual(2), {
      timeout: 2500,
    });
    expect(stopButton).toBeInTheDocument();
    resolveSecond({ active: false });
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "Stop" })).not.toBeInTheDocument(),
    );
  });
});

describe("ThreadChat steering", () => {
  function withAwaitingReply() {
    mocks.threadMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "user",
          agentName: "User",
          content: "hi there",
          timestamp: new Date().toISOString(),
        },
      ],
      hasMore: false,
    });
  }

  it("sends via steer (not sendMessage) while a reply is in flight, and does not disable the send button", async () => {
    withAwaitingReply();
    mocks.steer.mockResolvedValue({
      id: "m_steer",
      agentId: "user",
      agentName: "User",
      content: "wait, actually",
      timestamp: "2026-06-15T00:00:06Z",
    });
    renderThread();

    const input = await screen.findByPlaceholderText(/Steer the running reply/);
    fireEvent.change(input, { target: { value: "wait, actually" } });

    const sendBtn = screen.getByRole("button", { name: /send/i });
    expect(sendBtn).not.toBeDisabled();

    fireEvent.click(sendBtn);

    await waitFor(() => expect(mocks.steer).toHaveBeenCalledWith("th_1", "wait, actually"));
    expect(mocks.sendMessage).not.toHaveBeenCalled();
    expect(await screen.findByText("wait, actually")).toBeInTheDocument();
  });

  it("falls back to sendMessage when steer rejects with 409", async () => {
    withAwaitingReply();
    mocks.steer.mockRejectedValue(new Error("409: no turn in flight"));
    mocks.sendMessage.mockResolvedValue({
      id: "m_fallback",
      agentId: "user",
      agentName: "User",
      content: "fallback text",
      timestamp: "2026-06-15T00:00:07Z",
    });
    renderThread();

    const input = await screen.findByPlaceholderText(/Steer the running reply/);
    fireEvent.change(input, { target: { value: "fallback text" } });
    fireEvent.click(screen.getByRole("button", { name: /send/i }));

    await waitFor(() => expect(mocks.steer).toHaveBeenCalled());
    await waitFor(() =>
      expect(mocks.sendMessage).toHaveBeenCalledWith("th_1", "fallback text", undefined),
    );
  });

  it("clears the draft without retrying when remote steer delivery is uncertain", async () => {
    withAwaitingReply();
    mocks.steer.mockRejectedValue(
      new Error('502: {"error":{"code":"delivery_uncertain","message":"maybe delivered"}}'),
    );
    renderThread();

    const input = await screen.findByPlaceholderText(/Steer the running reply/);
    fireEvent.change(input, { target: { value: "do not duplicate" } });
    fireEvent.click(screen.getByRole("button", { name: /send/i }));

    await waitFor(() => expect(mocks.steer).toHaveBeenCalledWith("th_1", "do not duplicate"));
    await waitFor(() => expect(input).toHaveValue(""));
    expect(mocks.sendMessage).not.toHaveBeenCalled();
    expect(await screen.findByText(/may have arrived/i)).toBeInTheDocument();
  });
});

describe("ThreadChat draft (lazy thread creation)", () => {
  it("does not create the thread on mount and shows the thread placeholder", async () => {
    renderDraft();
    expect(await screen.findByText("No messages yet")).toBeInTheDocument();
    expect(mocks.createThread).not.toHaveBeenCalled();
    expect(mocks.threadGet).not.toHaveBeenCalled();
    expect(screen.getByPlaceholderText(/Message this thread/)).toBeInTheDocument();
  });

  it("creates the thread and posts on the first send, then swaps to the real url", async () => {
    const router = renderDraft();
    const textarea = await screen.findByPlaceholderText(/Message this thread/);
    fireEvent.change(textarea, { target: { value: "hi there" } });
    fireEvent.click(screen.getByLabelText("Send"));

    await waitFor(() => expect(mocks.createThread).toHaveBeenCalledWith("ag_alice"));
    await waitFor(() =>
      expect(mocks.sendMessage).toHaveBeenCalledWith("th_new", "hi there", undefined),
    );
    await waitFor(() => expect(router.state.location.pathname).toBe("/threads/th_new"));
  });
});

describe("ThreadChat rewind", () => {
  const u1 = { id: "u1", agentId: "user", agentName: "User", content: "first ask", timestamp: "2026-06-15T00:00:01Z" };
  const a1 = { id: "a1", agentId: "ag_alice", agentName: "Alice", content: "first answer", timestamp: "2026-06-15T00:00:02Z" };
  const u2 = { id: "u2", agentId: "user", agentName: "User", content: "second ask", timestamp: "2026-06-15T00:00:03Z" };
  const a2 = { id: "a2", agentId: "ag_alice", agentName: "Alice", content: "second answer", timestamp: "2026-06-15T00:00:04Z" };

  beforeEach(() => {
    sessionStorage.clear();
  });
  afterEach(() => {
    vi.restoreAllMocks();
    sessionStorage.clear();
  });

  it("rewinds to a user message and puts its text back in the composer", async () => {
    let rewound = false;
    mocks.threadMessages.mockImplementation(() =>
      Promise.resolve({ messages: rewound ? [u1, a1] : [u1, a1, u2, a2], hasMore: false }),
    );
    mocks.rewindToMessage.mockImplementation(() => {
      rewound = true;
      return Promise.resolve({ messagesRemoved: 2 });
    });
    vi.spyOn(window, "confirm").mockReturnValue(true);
    renderThread();

    expect(await screen.findByText("second answer")).toBeInTheDocument();
    const buttons = screen.getAllByTitle(/^(Undo sending|この発言を送る前に戻す)/);
    expect(buttons).toHaveLength(2);
    fireEvent.click(buttons[1]);

    await waitFor(() => expect(mocks.rewindToMessage).toHaveBeenCalledWith("th_1", "u2"));
    await waitFor(() => expect(screen.queryByText("second answer")).not.toBeInTheDocument());
    expect(screen.getByText("first answer")).toBeInTheDocument();
    expect((screen.getByRole("textbox") as HTMLTextAreaElement).value).toBe("second ask");
  });

  it("restores the transcript and clears the composer when the rewind fails", async () => {
    mocks.threadMessages.mockResolvedValue({ messages: [u1, a1, u2, a2], hasMore: false });
    mocks.rewindToMessage.mockRejectedValue(new Error("busy"));
    vi.spyOn(window, "confirm").mockReturnValue(true);
    const alertSpy = vi.spyOn(window, "alert").mockImplementation(() => {});
    vi.spyOn(console, "error").mockImplementation(() => {});
    renderThread();

    expect(await screen.findByText("second answer")).toBeInTheDocument();
    fireEvent.click(screen.getAllByTitle(/^(Undo sending|この発言を送る前に戻す)/)[1]);

    await waitFor(() => expect(alertSpy).toHaveBeenCalled());
    expect(screen.getByText("second answer")).toBeInTheDocument();
    expect((screen.getByRole("textbox") as HTMLTextAreaElement).value).toBe("");
  });

  it("offers no rewind while a reply is pending", async () => {
    mocks.threadMessages.mockResolvedValue({ messages: [u1, a1, u2], hasMore: false });
    mocks.live.mockResolvedValue({ active: true });
    renderThread();
    expect(await screen.findByText("second ask")).toBeInTheDocument();
    expect(screen.queryAllByTitle(/^(Undo sending|この発言を送る前に戻す)/)).toHaveLength(0);
  });

  it("drops rows another client rewound while the page reports more history", async () => {
    const old = Array.from({ length: 3 }, (_, i) => ({
      id: `o${i}`, agentId: "ag_alice", agentName: "Alice", content: `old ${i}`, timestamp: "2026-06-15T00:00:00Z",
    }));
    let page = { messages: [u1, a1, u2, a2], hasMore: true };
    mocks.threadMessages.mockImplementation((_id: string, _limit: number, before?: string) =>
      Promise.resolve(before ? { messages: old, hasMore: false } : page),
    );
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      renderThread();
      expect(await screen.findByText("second answer")).toBeInTheDocument();
      page = { messages: [old[2], u1, a1], hasMore: true };
      await vi.advanceTimersByTimeAsync(3100);
      await waitFor(() => expect(screen.queryByText("second answer")).not.toBeInTheDocument());
      expect(screen.queryByText("second ask")).not.toBeInTheDocument();
      expect(screen.getByText("first answer")).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("ThreadChat restart-pending confirmation dialog", () => {
  it("prompts for confirmation instead of showing an error, and resends with allowDuringRestart=true", async () => {
    mocks.sendMessage
      .mockRejectedValueOnce(
        new Error('409: {"error":{"code":"server_restarting","message":"server is restarting"}}'),
      )
      .mockResolvedValueOnce({
        id: "m_ok",
        agentId: "user",
        agentName: "User",
        content: "send during drain",
        timestamp: "2026-06-15T00:00:05Z",
      });

    renderThread();
    const input = await screen.findByPlaceholderText(/Message this thread/);
    fireEvent.change(input, { target: { value: "send during drain" } });
    fireEvent.click(screen.getByLabelText("Send"));

    expect(await screen.findByRole("dialog")).toBeInTheDocument();
    expect(screen.getByText("Server restart pending")).toBeInTheDocument();
    // Draft stays intact until confirmed.
    expect(input).toHaveValue("send during drain");

    fireEvent.click(screen.getByRole("button", { name: "Send anyway" }));

    await waitFor(() =>
      expect(mocks.sendMessage).toHaveBeenLastCalledWith(
        "th_1",
        "send during drain",
        undefined,
        true,
      ),
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(input).toHaveValue("");
  });
});
