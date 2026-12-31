import { get, post, del, patch } from "./httpClient";
import type { AgentMessageAttachment, ToolUse } from "./agentApi";

/** Reserved agentId used for messages posted by the human operator. */
export const USER_SENDER_ID = "user";

export interface ThreadMessageUsage {
  inputTokens: number;
  outputTokens: number;
  cacheReadInputTokens?: number;
  cacheCreationInputTokens?: number;
  costUSD?: number;
}

export interface ThreadInfo {
  id: string;
  agentId: string;
  agentName: string;
  agentStatus?: "online" | "offline" | "busy" | "unknown";
  name: string;
  sessionKey: string;
  createdAt: string;
  updatedAt: string;
  busy?: boolean;
}

export interface ThreadMessage {
  id: string;
  agentId: string;
  agentName: string;
  content: string;
  attachments?: AgentMessageAttachment[];
  timestamp: string;
  usage?: ThreadMessageUsage;
  thinking?: string;
  toolUses?: ToolUse[];
  model?: string;
  effort?: string;
  interrupted?: boolean;
}

export interface ThreadUnreadInfo {
  count: number;
  hasMore: boolean;
}

export interface ThreadLive {
  active: boolean;
  status?: string;
  thinking?: string;
  text?: string;
  toolUses?: ToolUse[];
  model?: string;
  effort?: string;
}

export const threadLastReadKey = (threadId: string) => `kojo.thread.lastRead.${threadId}`;
const legacyGroupLastReadKey = (threadId: string) => `kojo.groupdm.lastRead.${threadId}`;

export function getThreadLastRead(threadId: string): string | null {
  try {
    return (
      localStorage.getItem(threadLastReadKey(threadId)) ??
      localStorage.getItem(legacyGroupLastReadKey(threadId))
    );
  } catch {
    return null;
  }
}

export function setThreadLastRead(threadId: string, messageId: string): void {
  try {
    localStorage.setItem(threadLastReadKey(threadId), messageId);
  } catch {
    // storage unavailable
  }
}

export function clearThreadLastRead(threadId: string): void {
  try {
    localStorage.removeItem(threadLastReadKey(threadId));
    localStorage.removeItem(legacyGroupLastReadKey(threadId));
  } catch {
    // ignore
  }
}

export const threadApi = {
  list: (agentId?: string) =>
    get<{ threads: ThreadInfo[] }>(
      `/api/v1/threads${agentId ? `?agentId=${encodeURIComponent(agentId)}` : ""}`,
    ).then((r) => r.threads ?? []),

  get: (id: string) => get<ThreadInfo>(`/api/v1/threads/${id}`),

  create: (agentId: string) => post<ThreadInfo>("/api/v1/threads", { agentId }),

  rename: (id: string, name: string) =>
    patch<ThreadInfo>(`/api/v1/threads/${id}`, { name }),

  archive: (id: string) => del<{ ok: boolean }>(`/api/v1/threads/${id}`),

  messages: (id: string, limit = 50, before?: string) => {
    const params = new URLSearchParams({ limit: String(limit) });
    if (before) params.set("before", before);
    return get<{ messages: ThreadMessage[]; hasMore: boolean }>(
      `/api/v1/threads/${id}/messages?${params}`,
    ).then((r) => ({ messages: r.messages ?? [], hasMore: r.hasMore ?? false }));
  },

  clearMessages: (id: string) =>
    del<{ ok: boolean; deleted: number }>(`/api/v1/threads/${id}/messages`),

  sendMessage: (
    threadId: string,
    content: string,
    attachments?: AgentMessageAttachment[],
    allowDuringRestart?: boolean,
  ) =>
    post<ThreadMessage>(`/api/v1/threads/${threadId}/messages`, {
      content,
      ...(attachments && attachments.length > 0 ? { attachments } : {}),
      ...(allowDuringRestart ? { allowDuringRestart: true } : {}),
    }),

  steer: (threadId: string, content: string, allowDuringRestart?: boolean) =>
    post<ThreadMessage>(`/api/v1/threads/${threadId}/steer`, {
      content,
      ...(allowDuringRestart ? { allowDuringRestart: true } : {}),
    }),

  stop: (threadId: string) =>
    post<{ stopped: boolean }>(`/api/v1/threads/${threadId}/stop`, {}),

  live: (threadId: string) => get<ThreadLive>(`/api/v1/threads/${threadId}/live`),

  rewindToMessage: (threadId: string, msgId: string) =>
    post<{ messagesRemoved: number }>(`/api/v1/threads/${threadId}/messages/${msgId}/rewind`, {}),

  unread: (threadId: string, after?: string | null) =>
    get<ThreadUnreadInfo>(
      `/api/v1/threads/${threadId}/unread${after ? `?after=${encodeURIComponent(after)}` : ""}`,
    ),

  markRead: (threadId: string, messageId: string) =>
    post<{ ok: boolean }>(`/api/v1/threads/${threadId}/read`, { messageId }),
};
