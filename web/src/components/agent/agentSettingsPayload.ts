import type { AgentUpdateParams } from "../../lib/agentApi";
import { inferPiProviderMode, supportsEffort } from "../../lib/toolModels";

export interface AgentSettingsFormState {
  name: string;
  persona: string;
  publicProfile: string;
  publicProfileOverride: boolean;
  model: string;
  effort: string;
  tool: string;
  customBaseURL: string;
  thinkingMode: string;
  responseLanguage: string;
  workDir: string;
  cronExpr: string;
  timeoutMinutes: number;
  resumeIdleMinutes: number;
  backgroundMaxMinutes: number;
  silentStart: string;
  silentEnd: string;
  notifyDuringSilent: boolean;
  cronMessage: string;
  allowedTools: string[];
  allowProtectedPaths: string[];
  tts: {
    enabled: boolean;
    provider?: "gemini" | "grok";
    model: string;
    voice: string;
    stylePrompt: string;
  };
  disabledInjections: string[];
  codexApps?: boolean;
  /**
   * codex Fast service tier to send, or undefined to leave the stored
   * value untouched. Stock codex tool only.
   */
  codexFast?: boolean;
  /** Pi maxOutputTokens; 0 = server default. */
  maxOutputTokens: number;
}

/** Server default for Pi custom-preset maxOutputTokens (Go PiCustomDefaultMaxOutputTokens). */
export const PI_CUSTOM_DEFAULT_MAX_OUTPUT_TOKENS = 8192;
/** Server default for Google Gemini maxOutputTokens (Go GeminiDefaultMaxOutputTokens). */
export const GEMINI_DEFAULT_MAX_OUTPUT_TOKENS = 65536;
/** Server default for Anthropic Claude maxOutputTokens (Go PiMaxOutputTokensLimit). */
export const ANTHROPIC_DEFAULT_MAX_OUTPUT_TOKENS = 128000;
/** Server upper bound (Go PiMaxOutputTokensLimit). */
export const PI_MAX_OUTPUT_TOKENS_LIMIT = 128000;
/** Legacy alias kept for existing callers/tests. */
export const GEMINI_MAX_OUTPUT_TOKENS_LIMIT = PI_MAX_OUTPUT_TOKENS_LIMIT;

/** True for the tools whose output cap the maxOutputTokens setting drives. */
export function supportsMaxOutputTokens(tool: string): boolean {
  return tool === "pi";
}

/** Server default maxOutputTokens for the tool (+ optional model / customBaseURL). */
export function defaultMaxOutputTokensFor(tool: string, model = "", customBaseURL = ""): number {
  if (tool !== "pi") return GEMINI_DEFAULT_MAX_OUTPUT_TOKENS;
  const mode = inferPiProviderMode(model, customBaseURL);
  if (mode === "custom") return PI_CUSTOM_DEFAULT_MAX_OUTPUT_TOKENS;
  if (mode === "google") return GEMINI_DEFAULT_MAX_OUTPUT_TOKENS;
  return ANTHROPIC_DEFAULT_MAX_OUTPUT_TOKENS;
}

/** True for the backends driven by the codex CLI (codexApps applies). */
export function isCodexCLITool(tool: string): boolean {
  return tool === "codex" || tool === "custom-codex";
}

/**
 * True for the tool where the codex Fast service tier applies: the stock
 * codex backend only (a custom-codex endpoint has no OpenAI tiers).
 */
export function supportsCodexFast(tool: string): boolean {
  return tool === "codex";
}

/** Effective codexApps when the agent has no explicit value. */
export function defaultCodexApps(tool: string): boolean {
  return tool === "codex";
}

/**
 * True when `tool` requires the operator to supply a free-text CustomBaseURL.
 */
export function needsCustomURLFor(tool: string): boolean {
  return (
    tool === "custom-claude" ||
    tool === "custom-codex" ||
    tool === "custom-bare" ||
    tool === "custom" ||
    tool === "llama.cpp"
  );
}

/**
 * True when the tool stores a CustomBaseURL (and endpoint-bound custom API
 * key): every needsCustomURLFor tool, or `pi` when targeting a custom provider
 * preset (customBaseURL non-empty).
 */
export function usesCustomBaseURL(tool: string, customBaseURL = ""): boolean {
  return needsCustomURLFor(tool) || (tool === "pi" && customBaseURL.trim() !== "");
}

/**
 * True when baseURL is a Pi local preset (Ollama / LM Studio / llama-server on
 * http://127.0.0.1:<port>/v1).
 */
export function isLocalOpenCodeBaseURL(baseURL: string): boolean {
  try {
    const u = new URL(baseURL.trim());
    return u.protocol === "http:" && u.hostname === "127.0.0.1" && u.pathname === "/v1" &&
      !u.search && !u.hash && !u.username && !u.password;
  } catch {
    return false;
  }
}

/**
 * Whether the model field is populated from the endpoint's model list:
 * every free-URL custom backend, plus Pi on a local preset.
 */
export function discoversCustomModels(tool: string, baseURL: string): boolean {
  return needsCustomURLFor(tool) || (tool === "pi" && isLocalOpenCodeBaseURL(baseURL));
}

export function buildAgentSavePayload(state: AgentSettingsFormState): AgentUpdateParams {
  const trimmed = {
    name: state.name.trim(),
    persona: state.persona.trim(),
    model: state.model.trim(),
    tool: state.tool.trim(),
    workDir: state.workDir.trim(),
  };
  const publicProfilePart = state.publicProfileOverride
    ? { publicProfile: state.publicProfile.trim() }
    : {};
  const isPiCustom = trimmed.tool === "pi" && state.customBaseURL.trim() !== "";
  const emitEffort = supportsEffort(trimmed.tool) && !isPiCustom;
  return {
    name: trimmed.name,
    persona: trimmed.persona,
    ...publicProfilePart,
    publicProfileOverride: state.publicProfileOverride,
    model: trimmed.model,
    effort: emitEffort ? state.effort : undefined,
    tool: trimmed.tool,
    customBaseURL:
      trimmed.tool === "pi"
        ? state.customBaseURL.trim()
        : needsCustomURLFor(trimmed.tool)
          ? state.customBaseURL.trim()
          : undefined,
    thinkingMode: trimmed.tool === "custom-bare" ? state.thinkingMode : undefined,
    responseLanguage: state.responseLanguage.trim(),
    workDir: trimmed.workDir,
    cronExpr: state.cronExpr,
    timeoutMinutes: state.timeoutMinutes,
    resumeIdleMinutes: state.resumeIdleMinutes,
    backgroundMaxMinutes: state.backgroundMaxMinutes,
    silentStart: state.silentStart,
    silentEnd: state.silentEnd,
    notifyDuringSilent: state.notifyDuringSilent,
    cronMessage: state.cronMessage,
    allowedTools: trimmed.tool === "custom-claude" ? state.allowedTools : undefined,
    allowProtectedPaths:
      trimmed.tool === "claude" || trimmed.tool === "custom-claude"
        ? state.allowProtectedPaths
        : undefined,
    tts: {
      enabled: state.tts.enabled,
      provider: state.tts.provider === "grok" ? "grok" : undefined,
      model: state.tts.model || undefined,
      voice: state.tts.voice || undefined,
      stylePrompt: state.tts.stylePrompt.trim() || undefined,
    },
    disabledInjections: state.disabledInjections,
    codexApps: isCodexCLITool(trimmed.tool) ? state.codexApps : undefined,
    codexFast: supportsCodexFast(trimmed.tool) ? state.codexFast : undefined,
    maxOutputTokens: supportsMaxOutputTokens(trimmed.tool) ? state.maxOutputTokens : undefined,
  };
}
