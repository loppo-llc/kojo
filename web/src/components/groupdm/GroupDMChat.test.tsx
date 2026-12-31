import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { GroupDMChat } from "./GroupDMChat";

const mocks = vi.hoisted(() => ({
  groupGet: vi.fn(),
  groupMessages: vi.fn(),
  clearMessages: vi.fn(),
  setMaxHops: vi.fn(),
  setLastRead: vi.fn(),
  postUserMessage: vi.fn(),
}));

vi.mock("../../lib/groupdmApi", () => ({
  DEFAULT_GROUPDM_VENUE: "chatroom",
  USER_SENDER_ID: "user",
  DEFAULT_MAX_HOPS: 99,
  MAX_MAX_HOPS: 999,
  setLastRead: mocks.setLastRead,
  getLastRead: vi.fn(() => null),
  clearLastRead: vi.fn(),
  groupdmApi: {
    get: mocks.groupGet,
    messages: mocks.groupMessages,
    clearMessages: mocks.clearMessages,
    setStyle: vi.fn(),
    setVenue: vi.fn(),
    setCooldown: vi.fn(),
    setMaxHops: mocks.setMaxHops,
    postUserMessage: mocks.postUserMessage,
    markRead: vi.fn(() => Promise.resolve({ ok: true })),
    delete: vi.fn(),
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

function renderGroup() {
  const router = createMemoryRouter(
    [
      { path: "/", element: <div>Home</div> },
      { path: "/groupdms/:id", element: <GroupDMChat /> },
    ],
    { initialEntries: ["/groupdms/g1"] },
  );
  render(<RouterProvider router={router} />);
  return router;
}

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  Element.prototype.scrollTo = vi.fn() as unknown as typeof Element.prototype.scrollTo;
  mocks.groupGet.mockResolvedValue({
    id: "g1",
    name: "Team",
    members: [
      { agentId: "ag_alice", agentName: "Alice", status: "online" },
      { agentId: "ag_bob", agentName: "Bob", status: "offline" },
    ],
    cooldown: 0,
    style: "efficient",
    venue: "chatroom",
    createdAt: "2026-06-15T00:00:00Z",
    updatedAt: "2026-06-15T00:00:00Z",
  });
  mocks.groupMessages.mockResolvedValue({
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
  mocks.clearMessages.mockResolvedValue({ ok: true, deleted: 1 });
  mocks.postUserMessage.mockResolvedValue({
    id: "m_new",
    agentId: "user",
    agentName: "User",
    content: "hi there",
    timestamp: "2026-06-15T00:00:05Z",
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("GroupDMChat clear history", () => {
  it("clears message history from the header action", async () => {
    renderGroup();

    expect(await screen.findByText("hello history")).toBeInTheDocument();

    fireEvent.click(screen.getByTitle("Clear message history"));
    expect(await screen.findByText("Clear history?")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Clear" }));

    await waitFor(() => expect(mocks.clearMessages).toHaveBeenCalledWith("g1"));
    await waitFor(() => {
      expect(screen.queryByText("hello history")).not.toBeInTheDocument();
    });
    expect(screen.getByText("No messages yet")).toBeInTheDocument();
  });
});

describe("GroupDMChat unread tracking", () => {
  it("marks the latest fetched message as read", async () => {
    renderGroup();
    expect(await screen.findByText("hello history")).toBeInTheDocument();
    await waitFor(() => expect(mocks.setLastRead).toHaveBeenCalledWith("g1", "m1"));
  });
});

describe("GroupDMChat max hops setting", () => {
  it("shows the default and patches maxHops on submit", async () => {
    mocks.setMaxHops.mockResolvedValue({
      id: "g1",
      name: "Team",
      members: [],
      cooldown: 0,
      style: "efficient",
      maxHops: 8,
      createdAt: "2026-06-15T00:00:00Z",
      updatedAt: "2026-06-15T00:00:00Z",
    });
    renderGroup();

    const btn = await screen.findByTitle("Max relay hops (empty = default 99, max 999)");
    expect(btn).toHaveTextContent("99hops");

    fireEvent.click(btn);
    const input = screen.getByLabelText("Max hops");
    fireEvent.change(input, { target: { value: "8" } });
    fireEvent.submit(input.closest("form")!);

    await waitFor(() => expect(mocks.setMaxHops).toHaveBeenCalledWith("g1", 8));
    expect(
      await screen.findByTitle("Max relay hops (empty = default 99, max 999)"),
    ).toHaveTextContent("8hops");
  });
});

describe("GroupDMChat messages", () => {
  it("marks messages from external agents with a badge", async () => {
    mocks.groupMessages.mockResolvedValue({
      messages: [
        { id: "m1", agentId: "ag_alice", agentName: "Alice", content: "from kojo", timestamp: "2026-06-15T00:00:01Z" },
        { id: "m2", agentId: "xa_ext", agentName: "Codex", content: "from outside", timestamp: "2026-06-15T00:00:02Z" },
      ],
      hasMore: false,
    });
    renderGroup();

    expect(await screen.findByText("from outside")).toBeInTheDocument();
    expect(screen.getAllByText(/^(外部|external)$/)).toHaveLength(1);
  });

  it("offers no rewind button in a group room", async () => {
    mocks.groupMessages.mockResolvedValue({
      messages: [
        { id: "u1", agentId: "user", agentName: "User", content: "first ask", timestamp: "2026-06-15T00:00:01Z" },
        { id: "a1", agentId: "ag_alice", agentName: "Alice", content: "first answer", timestamp: "2026-06-15T00:00:02Z" },
      ],
      hasMore: false,
    });
    renderGroup();

    expect(await screen.findByText("first answer")).toBeInTheDocument();
    expect(screen.queryAllByTitle(/^(Undo sending|この発言を送る前に戻す)/)).toHaveLength(0);
  });
});

describe("GroupDMChat mention highlight", () => {
  it("badges messages that mention the user", async () => {
    mocks.groupMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "ag_alice",
          agentName: "Alice",
          content: "hey @user look at this",
          mentions: ["user"],
          timestamp: "2026-06-15T00:00:01Z",
        },
        {
          id: "m2",
          agentId: "ag_bob",
          agentName: "Bob",
          content: "just chatting",
          timestamp: "2026-06-15T00:00:02Z",
        },
      ],
      hasMore: false,
    });
    renderGroup();

    expect(await screen.findByText("just chatting")).toBeInTheDocument();
    expect(screen.getAllByTitle("Mentions you")).toHaveLength(1);
    const mentioned = screen.getByText("hey @user look at this").closest(".border-copper\\/60");
    expect(mentioned).not.toBeNull();
    expect(screen.getByText("just chatting").closest(".border-copper\\/60")).toBeNull();
  });
});

describe("GroupDMChat active replying indicator", () => {
  it("shows replying agents when activeAgents is non-empty", async () => {
    mocks.groupMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "user",
          agentName: "User",
          content: "hello everyone",
          timestamp: "2026-06-15T00:00:01Z",
        },
      ],
      hasMore: false,
      activeAgents: [
        { agentId: "ag_alice", agentName: "Alice" },
        { agentId: "ag_bob", agentName: "Bob" },
      ],
    });
    renderGroup();

    expect(await screen.findByText("hello everyone")).toBeInTheDocument();
    const status = await screen.findByRole("status");
    expect(status).toHaveTextContent(/Alice, Bob/);
  });

  it("hides replying indicator when activeAgents is empty", async () => {
    mocks.groupMessages.mockResolvedValue({
      messages: [
        {
          id: "m1",
          agentId: "ag_alice",
          agentName: "Alice",
          content: "all done",
          timestamp: "2026-06-15T00:00:01Z",
        },
      ],
      hasMore: false,
      activeAgents: [],
    });
    renderGroup();

    expect(await screen.findByText("all done")).toBeInTheDocument();
    expect(screen.queryByRole("status")).toBeNull();
  });
});

describe("GroupDMChat restart-pending confirmation dialog", () => {
  it("opens confirmation dialog on 409 server_restarting and resends with allowDuringRestart=true", async () => {
    mocks.postUserMessage
      .mockRejectedValueOnce(
        new Error('409: {"error":{"code":"server_restarting","message":"server is restarting"}}'),
      )
      .mockResolvedValueOnce({
        id: "m_ok",
        agentId: "user",
        agentName: "User",
        content: "group drain send",
        timestamp: "2026-06-15T00:00:05Z",
      });

    renderGroup();
    const input = await screen.findByPlaceholderText(/Message/);
    fireEvent.change(input, { target: { value: "group drain send" } });
    fireEvent.click(screen.getByLabelText("Send"));

    expect(await screen.findByRole("dialog")).toBeInTheDocument();
    expect(screen.getByText("Server restart pending")).toBeInTheDocument();
    expect(input).toHaveValue("group drain send");

    fireEvent.click(screen.getByRole("button", { name: "Send anyway" }));

    await waitFor(() =>
      expect(mocks.postUserMessage).toHaveBeenLastCalledWith(
        "g1",
        "group drain send",
        undefined,
        true,
      ),
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });
});
