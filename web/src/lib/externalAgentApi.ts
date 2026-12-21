import { get, post, put, patch, del } from "./httpClient";

export type ExternalPushKind = "webhook" | "muse_link";

export interface ExternalPushStatus {
  lastAttemptAt?: number;
  lastSuccessAt?: number;
  lastStatus?: number;
  lastError?: string;
  sentLastHour: number;
}

export interface ExternalPushConfig {
  enabled: boolean;
  kind: ExternalPushKind;
  webhookUrl?: string;
  hasBearerToken: boolean;
  museNodeId?: string;
  museSessionId?: string;
  museVmId?: string;
  hasMuseSdkToken?: boolean;
  hasMuseRefreshToken?: boolean;
  onlyWhenOffline: boolean;
  onlyWhenMentioned: boolean;
  debounceSec: number;
  minIntervalSec: number;
  maxPerHour: number;
  status: ExternalPushStatus;
}

export interface ExternalPushUpdate {
  enabled?: boolean;
  kind: ExternalPushKind;
  webhookUrl?: string;
  /** Omit to keep existing secret; "" to clear; non-empty to replace. */
  bearerToken?: string;
  museNodeId?: string;
  museSessionId?: string;
  museVmId?: string;
  /** Omit to keep existing secret; "" to clear; non-empty to replace. */
  museSdkToken?: string;
  /** Omit to keep existing secret; "" to clear; non-empty to replace. */
  museRefreshToken?: string;
  onlyWhenOffline?: boolean;
  onlyWhenMentioned?: boolean;
  debounceSec?: number;
  minIntervalSec?: number;
  maxPerHour?: number;
}

export interface ExternalPushTestResult {
  ok: boolean;
  status: number;
  durationMs: number;
  error?: string;
}

export type MusePairStage = "contact" | "password" | "otp" | "two_factor" | "done" | "error";

export interface MuseTwoFactorMethod {
  id: string;
  type: string;
}

export interface MusePairIssue {
  kind: "upstream" | "manual_check" | "invalid_step" | "generic";
  status?: number;
  type?: string;
}

export interface MusePairResponse {
  pairId?: string;
  nodeId?: string;
  stage: MusePairStage;
  passwordAvailable?: boolean;
  otpAvailable?: boolean;
  methods?: MuseTwoFactorMethod[];
  selectedMethod?: string;
  expiresAt?: number;
  issue?: MusePairIssue;
  agent?: ExternalAgent;
}

export interface MusePairStartRequest {
  sdkToken?: string;
  nodeId?: string;
  contact: string;
  region?: string;
}

export interface MusePairStepRequest {
  pairId: string;
  action: "password" | "otp" | "two_factor" | "send_code" | "select_method";
  value?: string;
  sessionId?: string;
  vmId?: string;
}

/** External AI agent registered by the owner (id "xa_..."). Mirrors the
 * server's externalAgentView. Times are unix millis. */
export interface ExternalAgent {
  id: string;
  name: string;
  description: string;
  paired: boolean;
  hasToken: boolean;
  nodeName?: string;
  enabled: boolean;
  ratePerMin: number;
  online: boolean;
  push?: ExternalPushConfig;
  pairingExpiresAt?: number;
  lastSeenAt?: number;
  createdAt: number;
  updatedAt: number;
}

export interface PairingCode {
  code: string;
  expiresAt: number;
  /** Present only when the external listener is running. */
  pairUrl?: string;
}

export interface ExternalNode {
  stableNodeId: string;
  nodeName: string;
  tailnetIps: string[];
  externalId: string;
  createdAt: number;
  updatedAt: number;
}

export function isExternalId(id: string): boolean {
  return id.startsWith("xa_");
}

export const externalAgentApi = {
  list: () =>
    get<{ externalAgents: ExternalAgent[] | null; listenerUrl?: string }>(
      "/api/v1/external-agents",
    ).then((r) => ({ agents: r.externalAgents ?? [], listenerUrl: r.listenerUrl ?? "" })),

  create: (name: string, description: string) =>
    post<ExternalAgent>("/api/v1/external-agents", { name, description }),

  update: (
    id: string,
    body: Partial<Pick<ExternalAgent, "name" | "description" | "enabled" | "ratePerMin">>,
  ) => patch<ExternalAgent>(`/api/v1/external-agents/${id}`, body),

  delete: (id: string) => del<unknown>(`/api/v1/external-agents/${id}`),

  pairingCode: (id: string) => post<PairingCode>(`/api/v1/external-agents/${id}/pairing-code`),

  revoke: (id: string) => post<ExternalAgent>(`/api/v1/external-agents/${id}/revoke`),

  updatePush: (id: string, body: ExternalPushUpdate) =>
    put<ExternalAgent>(`/api/v1/external-agents/${id}/push`, body),

  deletePush: (id: string) => del<ExternalAgent>(`/api/v1/external-agents/${id}/push`),

  testPush: (id: string) =>
    post<ExternalPushTestResult>(`/api/v1/external-agents/${id}/push/test`),

  startMusePair: (id: string, body: MusePairStartRequest) =>
    post<MusePairResponse>(`/api/v1/external-agents/${id}/push/muse-pair/start`, body),

  stepMusePair: (id: string, body: MusePairStepRequest) =>
    post<MusePairResponse>(`/api/v1/external-agents/${id}/push/muse-pair/step`, body),

  cancelMusePair: (id: string, pairId: string) =>
    del<void>(`/api/v1/external-agents/${id}/push/muse-pair/${encodeURIComponent(pairId)}`),

  listNodes: () =>
    get<{ nodes: ExternalNode[] | null }>("/api/v1/external-nodes").then((r) => r.nodes ?? []),

  deleteNode: (stableNodeId: string) =>
    del<unknown>(`/api/v1/external-nodes/${encodeURIComponent(stableNodeId)}`),
};
