import { get, post, del, patch, put } from "./httpClient";
import type { AgentMessageAttachment } from "./agentApi";

export type GroupDMStyle = "efficient" | "expressive";
export type NotifyMode = "realtime" | "digest" | "muted";
export type GroupDMVenue = "chatroom" | "colocated";
export const DEFAULT_GROUPDM_VENUE: GroupDMVenue = "chatroom";

/** Reserved agentId used for messages posted by the human user (operator). */
export const USER_SENDER_ID = "user";

/** Room kind: "group" = multi-agent room, "dm" = 1:1 agent-to-agent room. */
export type GroupDMKind = "group" | "dm";

/** Server default when maxHops is 0/unset. */
export const DEFAULT_MAX_HOPS = 99;
export const MAX_MAX_HOPS = 999;

export interface GroupDMInfo {
  id: string;
  name: string;
  kind?: GroupDMKind;
  members: GroupMember[];
  cooldown: number;
  style: GroupDMStyle;
  venue?: GroupDMVenue;
  maxHops?: number;
  externalTrust?: ExternalTrust;
  createdAt: string;
  updatedAt: string;
}

export type ExternalTrust = "untrusted" | "peer";

export interface GroupMember {
  agentId: string;
  agentName: string;
  kind?: "external";
  description?: string;
  status?: "online" | "offline" | "busy" | "unknown";
  notifyMode?: NotifyMode;
  digestWindow?: number;
}

export interface GroupActiveAgent {
  agentId: string;
  agentName: string;
}

export interface GroupMessage {
  id: string;
  agentId: string;
  agentName: string;
  content: string;
  attachments?: AgentMessageAttachment[];
  hop?: number;
  mentions?: string[];
  timestamp: string;
}

export interface UnreadInfo {
  count: number;
  mentionsUser: boolean;
  hasMore: boolean;
}

export const lastReadKey = (roomId: string) => `kojo.groupdm.lastRead.${roomId}`;

export function getLastRead(roomId: string): string | null {
  try {
    return localStorage.getItem(lastReadKey(roomId));
  } catch {
    return null;
  }
}

export function setLastRead(roomId: string, messageId: string): void {
  try {
    localStorage.setItem(lastReadKey(roomId), messageId);
  } catch {
    // storage unavailable
  }
}

export function clearLastRead(roomId: string): void {
  try {
    localStorage.removeItem(lastReadKey(roomId));
  } catch {
    // ignore
  }
}

export const groupdmApi = {
  list: () =>
    get<{ groups: GroupDMInfo[] }>("/api/v1/groupdms").then((r) => r.groups ?? []),

  get: (id: string) => get<GroupDMInfo>(`/api/v1/groupdms/${id}`),

  create: (
    name: string,
    memberIds: string[],
    opts?: {
      style?: GroupDMStyle;
      venue?: GroupDMVenue;
      cooldown?: number;
      notifyMembers?: boolean;
    },
  ) =>
    post<GroupDMInfo>("/api/v1/groupdms", { name, memberIds, ...(opts ?? {}) }),

  rename: (id: string, name: string) =>
    patch<GroupDMInfo>(`/api/v1/groupdms/${id}`, { name }),

  setCooldown: (id: string, cooldown: number) =>
    patch<GroupDMInfo>(`/api/v1/groupdms/${id}`, { cooldown }),

  setStyle: (id: string, style: GroupDMStyle) =>
    patch<GroupDMInfo>(`/api/v1/groupdms/${id}`, { style }),

  setVenue: (id: string, venue: GroupDMVenue) =>
    patch<GroupDMInfo>(`/api/v1/groupdms/${id}`, { venue }),

  setMaxHops: (id: string, maxHops: number) =>
    patch<GroupDMInfo>(`/api/v1/groupdms/${id}`, { maxHops }),

  openDM: (target: { memberIds: string[] }) =>
    post<GroupDMInfo>("/api/v1/dms", target),

  unread: (id: string, after?: string | null) =>
    get<UnreadInfo>(
      `/api/v1/groupdms/${id}/unread${after ? `?after=${encodeURIComponent(after)}` : ""}`,
    ),

  markRead: (id: string, messageId: string) =>
    post<{ ok: boolean }>(`/api/v1/groupdms/${id}/read`, { messageId }),

  addMember: (id: string, agentId: string, callerAgentId: string) =>
    post<GroupDMInfo>(`/api/v1/groupdms/${id}/members`, { agentId, callerAgentId }),

  setExternalTrust: (id: string, trust: ExternalTrust) =>
    put<unknown>(`/api/v1/groupdms/${id}/external-trust`, { trust }),

  leave: (id: string, agentId: string) =>
    del<{ ok: boolean }>(`/api/v1/groupdms/${id}/members/${agentId}`),

  delete: (id: string, notify = false) =>
    del<{ ok: boolean }>(`/api/v1/groupdms/${id}${notify ? "?notify=true" : ""}`),

  clearMessages: (id: string) =>
    del<{ ok: boolean; deleted: number }>(`/api/v1/groupdms/${id}/messages`),

  messages: (id: string, limit = 50, before?: string) => {
    const params = new URLSearchParams({ limit: String(limit) });
    if (before) params.set("before", before);
    return get<{
      messages: GroupMessage[];
      hasMore: boolean;
      activeAgents?: GroupActiveAgent[];
    }>(`/api/v1/groupdms/${id}/messages?${params}`).then((r) => ({
      messages: r.messages ?? [],
      hasMore: r.hasMore ?? false,
      activeAgents: r.activeAgents ?? [],
    }));
  },

  postMessage: (groupId: string, agentId: string, content: string) =>
    post<GroupMessage>(`/api/v1/groupdms/${groupId}/messages`, { agentId, content }),

  postUserMessage: (
    groupId: string,
    content: string,
    attachments?: AgentMessageAttachment[],
    allowDuringRestart?: boolean,
  ) =>
    post<GroupMessage>(`/api/v1/groupdms/${groupId}/user-messages`, {
      content,
      ...(attachments && attachments.length > 0 ? { attachments } : {}),
      ...(allowDuringRestart ? { allowDuringRestart: true } : {}),
    }),

  forAgent: (agentId: string) =>
    get<{ groups: GroupDMInfo[] }>(`/api/v1/agents/${agentId}/groups`).then(
      (r) => r.groups ?? [],
    ),
};
