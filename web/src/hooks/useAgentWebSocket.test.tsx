import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render } from "@testing-library/react";
import type { ChatEvent } from "../lib/agentApi";
import { useAgentWebSocket } from "./useAgentWebSocket";

class FakeWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;

  static instances: FakeWebSocket[] = [];

  readyState = FakeWebSocket.OPEN;
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onclose: ((event: CloseEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  close = vi.fn();
  send = vi.fn();

  constructor(readonly url: string) {
    FakeWebSocket.instances.push(this);
  }
}

function TestClient({
  onDisconnect,
  onEvent = vi.fn(),
  agentId = "demo",
}: {
  onDisconnect: () => void;
  onEvent?: (event: ChatEvent) => void;
  agentId?: string;
}) {
  useAgentWebSocket({
    agentId,
    onEvent,
    onDisconnect,
  });
  return null;
}

function receive(ws: FakeWebSocket, event: Partial<ChatEvent>) {
  ws.onmessage?.(new MessageEvent("message", { data: JSON.stringify(event) }));
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  FakeWebSocket.instances = [];
});

describe("useAgentWebSocket", () => {
  it("closes cleanly without running disconnect handlers on unmount", () => {
    vi.stubGlobal("WebSocket", FakeWebSocket);
    const onDisconnect = vi.fn();

    const { unmount } = render(<TestClient onDisconnect={onDisconnect} />);
    const ws = FakeWebSocket.instances[0];

    unmount();

    expect(ws.close).toHaveBeenCalledWith(1000, "route change");
    expect(ws.onclose).toBeNull();
    expect(onDisconnect).not.toHaveBeenCalled();
  });

  it("batches events but applies the end of a turn at once", () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);
    const onEvent = vi.fn();
    render(<TestClient onDisconnect={vi.fn()} onEvent={onEvent} />);
    const ws = FakeWebSocket.instances[0];

    receive(ws, { type: "text", delta: "a" });
    receive(ws, { type: "text", delta: "b" });
    expect(onEvent).not.toHaveBeenCalled();
    receive(ws, { type: "done" });
    expect(onEvent.mock.calls.map(([e]) => e.delta ?? e.type)).toEqual(["a", "b", "done"]);
  });

  it("applies the start of each turn at once, but not its later statuses", () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);
    const onEvent = vi.fn();
    render(<TestClient onDisconnect={vi.fn()} onEvent={onEvent} />);
    const ws = FakeWebSocket.instances[0];

    for (let turn = 0; turn < 2; turn++) {
      onEvent.mockClear();
      receive(ws, { type: "status", status: "thinking" });
      expect(onEvent).toHaveBeenCalledTimes(1);
      receive(ws, { type: "status", status: "thinking" });
      expect(onEvent).toHaveBeenCalledTimes(1);
      receive(ws, { type: "done" });
      expect(onEvent).toHaveBeenCalledTimes(3);
    }
  });

  it("applies buffered events before reporting a disconnect", () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);
    const log: string[] = [];
    render(
      <TestClient onDisconnect={() => log.push("disconnect")} onEvent={(e) => log.push(e.delta ?? "")} />,
    );
    const ws = FakeWebSocket.instances[0];

    receive(ws, { type: "text", delta: "a" });
    act(() => ws.onclose?.(new CloseEvent("close")));
    expect(log).toEqual(["a", "disconnect"]);
  });

  it("drops buffered events when the agent changes", () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);
    const onEvent = vi.fn();
    const { rerender } = render(<TestClient onDisconnect={vi.fn()} onEvent={onEvent} />);

    receive(FakeWebSocket.instances[0], { type: "text", delta: "a" });
    rerender(<TestClient onDisconnect={vi.fn()} onEvent={onEvent} agentId="other" />);
    vi.advanceTimersByTime(5000);
    expect(onEvent).not.toHaveBeenCalled();
  });
});
