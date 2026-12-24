import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { Dashboard } from "./Dashboard";
import { setSafety } from "../lib/safety";

const mocks = vi.hoisted(() => ({
  groupList: vi.fn(),
  unread: vi.fn(),
  openDM: vi.fn(),
  threadList: vi.fn(),
  threadUnread: vi.fn(),
  threadCreate: vi.fn(),
  agentList: vi.fn(),
  clearAttention: vi.fn(),
  sessionsList: vi.fn(),
  peersList: vi.fn(),
}));

vi.mock("../lib/groupdmApi", () => ({
  groupdmApi: {
    list: mocks.groupList,
    unread: mocks.unread,
    openDM: mocks.openDM,
    create: vi.fn(),
  },
  getLastRead: vi.fn((roomId: string) => (roomId === "g1" ? "m9" : null)),
}));

vi.mock("../lib/threadApi", () => ({
  threadApi: {
    list: mocks.threadList,
    unread: mocks.threadUnread,
    create: mocks.threadCreate,
  },
  getThreadLastRead: vi.fn((threadId: string) => (threadId === "th_1" ? "tm_1" : null)),
}));

vi.mock("../lib/api", () => ({
  api: { sessions: { list: mocks.sessionsList } },
}));

// Partial mock: keep the real module (pure helpers like
// isTurnErrorPreview) and replace only the network-touching agentApi.
vi.mock("../lib/agentApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/agentApi")>()),
  agentApi: {
    list: mocks.agentList,
    cronPaused: vi.fn().mockResolvedValue(false),
    setCronPaused: vi.fn(),
    forceReclaim: vi.fn(),
    clearAttention: mocks.clearAttention,
  },
}));

vi.mock("../lib/peerApi", () => ({
  peersApi: { list: mocks.peersList },
}));

vi.mock("../hooks/usePushNotifications", () => ({
  usePushNotifications: () => ({ state: "granted", loading: false, subscribe: vi.fn() }),
}));

vi.mock("./agent/AgentAvatar", () => ({
  AgentAvatar: ({ name }: { name: string }) => <span data-testid="avatar">{name}</span>,
}));

const room = (over: Record<string, unknown>) => ({
  id: "g1",
  name: "Team",
  kind: "group",
  members: [
    { agentId: "ag_a", agentName: "Alice" },
    { agentId: "ag_b", agentName: "Bob" },
  ],
  cooldown: 0,
  style: "efficient",
  createdAt: "2026-06-15T00:00:00Z",
  updatedAt: "2026-06-15T00:00:00Z",
  ...over,
});

function renderDashboard(initialPath = "/", variant: "page" | "sidebar" = "page") {
  const router = createMemoryRouter(
    [
      { path: "/", element: <Dashboard variant={variant} /> },
      { path: "/agents/:id", element: <Dashboard variant={variant} /> },
      { path: "/threads/new", element: <div>draft thread page</div> },
      { path: "/threads/:id", element: <Dashboard variant={variant} /> },
      { path: "/groupdms/:id", element: <div>room page</div> },
    ],
    { initialEntries: [initialPath] },
  );
  render(<RouterProvider router={router} />);
  return router;
}

beforeEach(() => {
  mocks.sessionsList.mockResolvedValue([]);
  mocks.peersList.mockResolvedValue({ items: [] });
  mocks.agentList.mockResolvedValue([
    {
      id: "ag_a",
      name: "Alice",
      tool: "claude",
      createdAt: "2026-06-15T00:00:00Z",
      updatedAt: "2026-06-15T00:00:00Z",
    },
  ]);
  mocks.groupList.mockResolvedValue([
    room({ id: "g1", name: "Team" }),
  ]);
  mocks.unread.mockImplementation((id: string) =>
    Promise.resolve(
      id === "g1"
        ? { count: 3, mentionsUser: true, hasMore: false }
        : { count: 0, mentionsUser: false, hasMore: false },
    ),
  );
  mocks.threadList.mockResolvedValue([
    {
      id: "th_1",
      agentId: "ag_a",
      agentName: "Alice",
      name: "Duct DIY",
      sessionKey: "thread:th_1",
      createdAt: "2026-06-15T00:00:00Z",
      updatedAt: "2026-06-15T01:00:00Z",
    },
  ]);
  mocks.threadUnread.mockImplementation((id: string) =>
    Promise.resolve(
      id === "th_1" ? { count: 2, hasMore: false } : { count: 0, hasMore: false },
    ),
  );
  mocks.openDM.mockResolvedValue(room({ id: "d1", name: "Alice, Bob", kind: "dm" }));
  mocks.clearAttention.mockResolvedValue({ attention: false, cleared: true });
  mocks.threadCreate.mockResolvedValue({
    id: "th_new",
    agentId: "ag_a",
    agentName: "Alice",
    name: "無題のスレッド",
    sessionKey: "thread:th_new",
    createdAt: "2026-06-15T00:00:00Z",
    updatedAt: "2026-06-15T00:00:00Z",
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  localStorage.clear();
});

describe("Dashboard agent effort", () => {
  function setAgent(over: Record<string, unknown> = {}) {
    mocks.agentList.mockResolvedValue([{
      id: "ag_a",
      name: "Alice",
      tool: "codex",
      model: "gpt-6-astra",
      effort: "xhigh",
      createdAt: "2026-06-15T00:00:00Z",
      updatedAt: "2026-06-15T00:00:00Z",
      ...over,
    }]);
  }

  it.each(["page", "sidebar"] as const)("shows model and configured effort in the %s list", async (variant) => {
    setAgent();
    renderDashboard("/", variant);
    expect(await screen.findByText("gpt-6-astra")).toBeInTheDocument();
    const effort = screen.getByTitle("Configured effort: xhigh");
    expect(effort).toHaveTextContent("xhigh");
    expect(effort).toHaveClass("shrink-0");
    expect(screen.getByTitle("gpt-6-astra").parentElement).toBe(effort.parentElement);
  });

  it.each(["", undefined])("labels unset effort (%s) as default without inventing a level", async (effort) => {
    setAgent({ effort });
    renderDashboard();
    expect(await screen.findByTitle("Configured effort: default (CLI config)")).toHaveTextContent("default");
    expect(screen.queryByText("medium")).not.toBeInTheDocument();
  });

  it("shows explicit effort even when the model is left to the CLI", async () => {
    setAgent({ model: "", effort: "high" });
    renderDashboard();
    expect(await screen.findByTitle("Configured effort: high")).toHaveTextContent("high");
    expect(screen.queryByText("gpt-6-astra")).not.toBeInTheDocument();
  });

  it.each(["claude", "grok"])("shows configured effort for %s", async (tool) => {
    setAgent({ tool, model: tool === "claude" ? "opus" : "grok-4.6", effort: "high" });
    renderDashboard();
    expect(await screen.findByTitle("Configured effort: high")).toHaveTextContent("high");
  });

  it.each(["custom-claude", "custom-codex", "custom-bare"])("does not show unused effort for %s", async (tool) => {
    setAgent({ tool, model: "custom-model", effort: "high" });
    renderDashboard();
    expect(await screen.findByText("custom-model")).toBeInTheDocument();
    expect(screen.queryByTitle(/Configured effort:/)).not.toBeInTheDocument();
    expect(screen.queryByText("high")).not.toBeInTheDocument();
  });
});

describe("Dashboard room list & nested threads", () => {
  it("renders threads nested under their owning agent without a separate Threads section", async () => {
    const router = renderDashboard();
    const threadRow = await screen.findByText("Duct DIY");
    expect(threadRow).toBeInTheDocument();
    expect(screen.queryByText(/^Threads ·/)).not.toBeInTheDocument();
    expect(screen.getByText("Group DMs · 1")).toBeInTheDocument();
    // Clicking a nested thread navigates to /threads/:id.
    fireEvent.click(threadRow);
    await waitFor(() => expect(router.state.location.pathname).toBe("/threads/th_1"));
  });

  it("completely collapses and expands an agent's thread list", async () => {
    mocks.threadList.mockResolvedValue([
      {
        id: "th_1",
        agentId: "ag_a",
        agentName: "Alice",
        name: "Thread Alpha",
        sessionKey: "thread:th_1",
        createdAt: "2026-06-15T00:00:00Z",
        updatedAt: "2026-06-15T02:00:00Z",
      },
      {
        id: "th_2",
        agentId: "ag_a",
        agentName: "Alice",
        name: "Thread Beta",
        sessionKey: "thread:th_2",
        createdAt: "2026-06-15T00:00:00Z",
        updatedAt: "2026-06-15T01:00:00Z",
      },
    ]);
    renderDashboard();
    expect(await screen.findByText("Thread Alpha")).toBeInTheDocument();
    expect(screen.getByText("Thread Beta")).toBeInTheDocument();

    const toggle = screen.getByRole("button", { name: "Collapse threads for Alice (2)" });
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(toggle);

    // Completely collapsed: neither thread row is rendered.
    expect(screen.queryByText("Thread Alpha")).not.toBeInTheDocument();
    expect(screen.queryByText("Thread Beta")).not.toBeInTheDocument();

    const expandToggle = screen.getByRole("button", { name: "Expand threads for Alice (2)" });
    expect(expandToggle).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(expandToggle);

    expect(await screen.findByText("Thread Alpha")).toBeInTheDocument();
    expect(screen.getByText("Thread Beta")).toBeInTheDocument();
  });

  it("keeps a two-member dm room under Group DMs", async () => {
    mocks.groupList.mockResolvedValue([
      room({ id: "g1", name: "Team" }),
      room({
        id: "d2",
        name: "Alice, Bob",
        kind: "dm",
        members: [
          { agentId: "ag_a", agentName: "Alice" },
          { agentId: "ag_b", agentName: "Bob" },
        ],
      }),
    ]);
    renderDashboard();
    expect(await screen.findByText("Group DMs · 2")).toBeInTheDocument();
  });

  it("aborts a pending peer session list on unmount", async () => {
    let peerSignal: AbortSignal | undefined;
    mocks.peersList.mockResolvedValue({
      items: [{ deviceId: "p_off", name: "offline", isSelf: false }],
    });
    mocks.sessionsList.mockImplementation((peerId?: string, signal?: AbortSignal) => {
      if (!peerId) return Promise.resolve([]);
      peerSignal = signal;
      return new Promise(() => {});
    });
    renderDashboard();
    await waitFor(() => expect(peerSignal).toBeDefined());
    expect(peerSignal!.aborted).toBe(false);
    cleanup();
    expect(peerSignal!.aborted).toBe(true);
  });

  it("renders unread and mention badges for rooms and threads", async () => {
    renderDashboard();
    expect(await screen.findByLabelText("3 unread")).toBeInTheDocument();
    expect(screen.getByLabelText("Mentions you")).toBeInTheDocument();
    expect(await screen.findByLabelText("2 unread")).toBeInTheDocument();
    await waitFor(() => expect(mocks.unread).toHaveBeenCalledWith("g1", "m9"));
    await waitFor(() => expect(mocks.threadUnread).toHaveBeenCalledWith("th_1", "tm_1"));
  });

  it("navigates to a draft thread at /threads/new without creating it (lazy creation)", async () => {
    const router = renderDashboard();
    fireEvent.click(await screen.findByLabelText("New thread with Alice"));
    await waitFor(() => expect(router.state.location.pathname).toBe("/threads/new"));
    expect(router.state.location.search).toBe("?agent=ag_a");
    expect(mocks.threadCreate).not.toHaveBeenCalled();
  });
});

describe("Dashboard agent error badge", () => {
  const erroredAgent = (over: Record<string, unknown> = {}) => ({
    id: "ag_err",
    name: "Broken",
    tool: "claude",
    createdAt: "2026-06-15T00:00:00Z",
    updatedAt: "2026-06-15T00:00:00Z",
    lastMessage: {
      role: "system",
      content: "⚠️ Error: API error (status 402 Payment Required): balance exhausted",
      timestamp: "2026-06-15T01:00:00Z",
    },
    lastMessageAt: 1750000000000,
    ...over,
  });

  it("badges an agent whose last transcript entry is a turn error", async () => {
    mocks.agentList.mockResolvedValue([erroredAgent()]);
    renderDashboard();
    expect(await screen.findByText("Error")).toBeInTheDocument();
  });

  it("suppresses the badge while a retry turn is in flight (busy)", async () => {
    mocks.agentList.mockResolvedValue([erroredAgent({ busy: true })]);
    renderDashboard();
    await screen.findAllByText("Broken");
    expect(screen.queryByText("Error")).not.toBeInTheDocument();
  });

  it("does not badge a healthy last message", async () => {
    mocks.agentList.mockResolvedValue([
      erroredAgent({
        lastMessage: { role: "assistant", content: "done", timestamp: "2026-06-15T01:00:00Z" },
      }),
    ]);
    renderDashboard();
    await screen.findAllByText("Broken");
    expect(screen.queryByText("Error")).not.toBeInTheDocument();
  });

  it("ranks an errored agent above idle agents regardless of recency", async () => {
    mocks.agentList.mockResolvedValue([
      {
        id: "ag_ok",
        name: "Healthy",
        tool: "claude",
        createdAt: "2026-06-15T00:00:00Z",
        updatedAt: "2026-06-15T00:00:00Z",
        lastMessage: { role: "assistant", content: "hi", timestamp: "2026-06-16T00:00:00Z" },
        lastMessageAt: 1760000000000, // newer than the errored agent
      },
      erroredAgent(),
    ]);
    renderDashboard();
    await screen.findByText("Error");
    const names = screen
      .getAllByText(/^(Broken|Healthy)$/)
      .map((el) => el.textContent)
      // AgentAvatar mock also renders the name; keep first occurrence order.
      .filter((v, i, arr) => arr.indexOf(v) === i);
    expect(names).toEqual(["Broken", "Healthy"]);
  });
});

describe("Dashboard agent attention", () => {
  const agent = (over: Record<string, unknown> = {}) => ({
    id: "ag_a",
    name: "Alice",
    tool: "claude",
    createdAt: "2026-06-15T00:00:00Z",
    updatedAt: "2026-06-15T00:00:00Z",
    ...over,
  });

  it("badges a paged agent and shows the reason inline", async () => {
    mocks.agentList.mockResolvedValue([
      agent({ attention: true, attentionReason: "デプロイの承認が要る", attentionAt: 1760000000000 }),
    ]);
    renderDashboard();
    expect(await screen.findByText("Wants you")).toBeInTheDocument();
    expect(screen.getByText("デプロイの承認が要る")).toBeInTheDocument();
  });

  it("shows no badge when the agent has not paged", async () => {
    mocks.agentList.mockResolvedValue([agent()]);
    renderDashboard();
    await screen.findAllByText("Alice");
    expect(screen.queryByText("Wants you")).not.toBeInTheDocument();
  });

  it("lets the blocking awaiting-answer state win over a page", async () => {
    mocks.agentList.mockResolvedValue([
      agent({ awaitingAnswer: true, attention: true, attentionReason: "見て" }),
    ]);
    renderDashboard();
    expect(await screen.findByText("Awaiting answer")).toBeInTheDocument();
    expect(screen.queryByText("Wants you")).not.toBeInTheDocument();
  });

  it("ranks a paged agent above busy and idle, below awaiting answer", async () => {
    mocks.agentList.mockResolvedValue([
      agent({ id: "ag_idle", name: "Idle", lastMessageAt: 1770000000000 }),
      agent({ id: "ag_busy", name: "Busy", busy: true, lastMessageAt: 1770000000000 }),
      agent({ id: "ag_page", name: "Paged", attention: true, lastMessageAt: 1000 }),
      agent({ id: "ag_ask", name: "Asking", awaitingAnswer: true, lastMessageAt: 1000 }),
    ]);
    renderDashboard();
    await screen.findByText("Wants you");
    const names = screen
      .getAllByText(/^(Idle|Busy|Paged|Asking)$/)
      .map((el) => el.textContent)
      .filter((v, i, arr) => arr.indexOf(v) === i);
    expect(names).toEqual(["Asking", "Paged", "Busy", "Idle"]);
  });

  it("keeps the badge while the agent's chat is open", async () => {
    mocks.agentList.mockResolvedValue([
      agent({ id: "ag_page", name: "Paged", attention: true, attentionReason: "見て" }),
    ]);
    renderDashboard("/agents/ag_page");
    expect(await screen.findByText("Wants you")).toBeInTheDocument();
    expect(mocks.clearAttention).not.toHaveBeenCalled();
  });

  it("shows stacked attention count when more than one page is pending", async () => {
    mocks.agentList.mockResolvedValue([
      agent({
        id: "ag_multi",
        name: "Multi",
        attention: true,
        attentionReason: "最新",
        attentionAt: 1760000000000,
        attentionCount: 3,
      }),
    ]);
    renderDashboard();
    expect(await screen.findByText("Wants you")).toBeInTheDocument();
    expect(screen.getByLabelText("3 calls")).toHaveTextContent("3");
  });
});

describe("Dashboard safety", () => {
  afterEach(() => setSafety({ enabled: false, allowedAgentIds: [], ngWords: "" }));

  it("lists only allowed agents and rooms made up of them", async () => {
    mocks.agentList.mockResolvedValue(
      [["ag_a", "Alice"], ["ag_b", "Bob"], ["ag_c", "Carol"]].map(([id, name]) => ({
        id,
        name,
        tool: "claude",
        createdAt: "2026-06-15T00:00:00Z",
        updatedAt: "2026-06-15T00:00:00Z",
      })),
    );
    mocks.groupList.mockResolvedValue([
      room({ id: "g1", name: "Open room" }),
      room({
        id: "g2",
        name: "Hidden room",
        members: [
          { agentId: "ag_a", agentName: "Alice" },
          { agentId: "ag_c", agentName: "Carol" },
        ],
      }),
    ]);
    setSafety({ enabled: true, allowedAgentIds: ["ag_a", "ag_b"] });
    renderDashboard();
    expect(await screen.findByText("Open room")).toBeInTheDocument();
    expect((await screen.findAllByText("Bob")).length).toBeGreaterThan(0);
    expect(screen.queryByText("Hidden room")).not.toBeInTheDocument();
    expect(screen.queryByText(/Carol/)).not.toBeInTheDocument();

    act(() => setSafety({ enabled: false }));
    expect(screen.getByText("Hidden room")).toBeInTheDocument();
    expect(screen.getAllByText(/Carol/).length).toBeGreaterThan(0);
  });
});
