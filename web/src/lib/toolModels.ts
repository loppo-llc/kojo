/** Per-backend model whitelist, harness definitions, and effort ladders. */

export interface ToolModelConfig {
  default: string;
  models: string[];
}

export const piAnthropicModels = [
  "claude-sonnet-5-6",
  "claude-sonnet-5-5",
  "claude-sonnet-5",
  "claude-sonnet-4-6",
  "claude-opus-5-6",
  "claude-opus-5-5",
  "claude-opus-5",
  "claude-fable-5-2",
  "claude-fable-5-1",
  "claude-fable-5",
  "claude-opus-4-8",
  "claude-opus-4-7",
  "claude-opus-4-6",
  "claude-haiku-5-5",
] as const;

export const piGeminiModels = [
  "gemini-helium",
  "gemini-4-neon",
  "gemini-4-hydrogen",
  "gemini-4-carbon",
  "gemini-4-argon",
  "gemini-3.8-flash",
] as const;

export type PiProviderMode = "anthropic" | "google" | "custom";

/** Infer the Pi provider mode from the stored (model, customBaseURL) pair. */
export function inferPiProviderMode(model: string, customBaseURL: string): PiProviderMode {
  if (customBaseURL.trim() !== "") return "custom";
  const m = model.trim();
  if (m === "flash" || m.startsWith("gemini-") || m.startsWith("google/")) return "google";
  return "anthropic";
}

/** Models offered for a specific Pi built-in provider. */
export function piModelsForProvider(mode: PiProviderMode): string[] {
  if (mode === "anthropic") return [...piAnthropicModels];
  if (mode === "google") return [...piGeminiModels];
  return [];
}

/** Default model for a Pi built-in provider. */
export function defaultPiModelForProvider(mode: PiProviderMode): string {
  if (mode === "google") return "gemini-4-argon";
  if (mode === "anthropic") return "claude-sonnet-5-6";
  return "";
}

export const toolModels: Record<string, ToolModelConfig> = {
  claude: {
    default: "sonnet",
    models: ["sonnet", "claude-sonnet-5-6", "claude-sonnet-5-5", "claude-sonnet-5", "claude-sonnet-4-6", "opus", "claude-opus-5-6", "claude-opus-5-5", "claude-opus-5", "fable", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "haiku", "claude-haiku-5-5"],
  },
  codex: {
    default: "gpt-6.3-astra",
    models: [
      "gpt-6.2-sol",
      "gpt-6.3-astra",
      "gpt-6.2-astra",
      "gpt-6.1-terra",
      "gpt-6.1-sol",
      "gpt-6-astra",
      "gpt-6-sol",
      "gpt-6-luna",
      "gpt-5.6-sol",
      "gpt-5.6-terra",
      "gpt-5.6-luna",
      "gpt-5.5",
      "gpt-5.4",
      "gpt-5.4-mini",
      "gpt-5.3-codex",
      "gpt-5.2",
    ],
  },
  grok: {
    default: "grok-4.7",
    models: ["grok-4.7", "grok-4.7-build-fast", "grok-4.6", "grok-4.5"],
  },
  // pi runs API-key backed providers (Anthropic, Google Gemini, and whitelisted
  // custom OpenAI-compatible presets) through Pi (`@earendil-works/pi-coding-agent`).
  pi: {
    default: "claude-sonnet-5-6",
    models: [
      "claude-sonnet-5-6",
      "claude-sonnet-5-5",
      "claude-sonnet-5",
      "claude-sonnet-4-6",
      "claude-opus-5-6",
      "claude-opus-5-5",
      "claude-opus-5",
      "claude-fable-5-2",
      "claude-fable-5-1",
      "claude-fable-5",
      "claude-opus-4-8",
      "claude-opus-4-7",
      "claude-opus-4-6",
      "claude-haiku-5-5",
      "gemini-helium",
      "gemini-4-neon",
      "gemini-4-hydrogen",
      "gemini-4-carbon",
      "gemini-4-argon",
      "gemini-3.8-flash",
    ],
  },
  // gemini-agy runs the Antigravity CLI (agy) signed in with the operator's
  // Google account.
  "gemini-agy": {
    default: "",
    models: ["gemini-helium", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5", "gpt-oss-120b-medium"],
  },
  // The custom-* backends have no fixed model list: the operator supplies
  // the endpoint and useCustomModels fetches whatever it advertises.
  "custom-claude": {
    default: "",
    models: [],
  },
  "custom-codex": {
    default: "",
    models: [],
  },
  "custom-bare": {
    default: "",
    models: [],
  },
};

/** User-facing harness identifiers for the Harness -> Model -> Effort UI. */
export type HarnessId = "claude" | "codex" | "grok" | "pi" | "gemini-agy" | "custom-bare";

export const HARNESS_ORDER: readonly HarnessId[] = [
  "claude",
  "codex",
  "grok",
  "pi",
  "gemini-agy",
  "custom-bare",
];

/** Map any stored/legacy tool id onto its UI harness. */
export function harnessForTool(tool: string): HarnessId {
  switch (tool) {
    case "claude":
    case "custom-claude":
    case "custom":
      return "claude";
    case "codex":
    case "custom-codex":
      return "codex";
    case "grok":
      return "grok";
    case "pi":
    case "gemini":
    case "gemini-api":
    case "custom-opencode":
      return "pi";
    case "gemini-agy":
      return "gemini-agy";
    case "custom-bare":
    case "llama.cpp":
      return "custom-bare";
    default:
      return "claude";
  }
}

/** Whether a tool uses the custom-endpoint variant of its CLI harness. */
export function isCustomEndpointVariant(tool: string): boolean {
  return tool === "custom-claude" || tool === "custom-codex" || tool === "custom";
}

/** Whether a harness supports a custom-endpoint toggle (claude / codex). */
export function harnessSupportsCustomEndpoint(h: HarnessId): boolean {
  return h === "claude" || h === "codex";
}

/** Return the default model for a given tool. */
export function defaultModelForTool(tool: string): string {
  return toolModels[tool]?.default ?? "sonnet";
}

/** Return available models for a given tool. */
export function modelsForTool(tool: string): string[] {
  return toolModels[tool]?.models ?? [];
}

/** Effort levels shared by Claude/Grok/Pi. Codex models before gpt-5.6 omit "max". */
export const effortLevels = ["low", "medium", "high", "xhigh", "max"] as const;
export type EffortLevel = (typeof effortLevels)[number];

const xhighModels = new Set(["opus", "sonnet", "fable", "haiku", "claude-haiku-5-5", "claude-sonnet-5-6", "claude-sonnet-5-5", "claude-sonnet-5", "claude-opus-5-6", "claude-opus-5-5", "claude-opus-5", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5", "claude-opus-4-8", "claude-opus-4-7"]);
const codexEffortModels = new Set(toolModels.codex.models);
const codexMaxModels = new Set(["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"]);
const codexLowDefaultModels = new Set(["gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6-astra"]);
const codexXhighDefaultModels = new Set(["gpt-5.5"]);
const claudeMediumDefaultModels = new Set(["opus", "claude-opus-5-6", "claude-opus-5-5", "sonnet", "claude-sonnet-5-6", "haiku", "claude-haiku-5-5"]);
const grokEffortModels = new Set(toolModels.grok.models);
const agyEffortModels = new Set(["", "gemini-helium", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5"]);
const geminiEffortModels = new Set<string>([...piGeminiModels, "flash"]);
const geminiHighDefaultModels = new Set(["gemini-helium", "gemini-4-neon", "gemini-4-hydrogen"]);
const geminiXhighModels = new Set(["gemini-helium", "gemini-4-neon", "gemini-4-hydrogen"]);
const piAnthropicSet = new Set<string>(piAnthropicModels);
const grokXhighModels = new Set(["grok-4.7", "grok-4.7-build-fast", "grok-4.6"]);
const defaultXhighModels = new Set(["claude-opus-4-7"]);

export function supportsEffort(tool: string): boolean {
  return tool === "claude" || tool === "grok" || tool === "codex" || tool === "pi" || tool === "gemini-agy";
}

const codexUltraModels = new Set(["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-5.6-sol", "gpt-5.6-terra"]);
const codexPersistentModels = new Set(["gpt-6.3-astra"]);

export function sessionEffortLevelsForModel(model: string, tool?: string): string[] {
  const levels: string[] = [...effortLevelsForModel(model, tool)];
  if (codexUltraModels.has(model)) levels.push("ultra");
  if (codexPersistentModels.has(model)) levels.push("persistent");
  return levels;
}

/** Return available effort levels for a given model. */
export function effortLevelsForModel(model: string, tool?: string): readonly EffortLevel[] {
  if (tool === "gemini-agy") {
    if (!agyEffortModels.has(model)) return [];
    return geminiXhighModels.has(model) ? (["low", "medium", "high", "xhigh"] as const) : (["low", "medium", "high"] as const);
  }
  if (tool === "pi") {
    if (!model) return ["low", "medium", "high"] as const;
    if (geminiEffortModels.has(model)) {
      return geminiXhighModels.has(model) ? (["low", "medium", "high", "xhigh"] as const) : (["low", "medium", "high"] as const);
    }
    if (piAnthropicSet.has(model)) {
      return xhighModels.has(model) ? effortLevels : effortLevels.filter((e) => e !== "xhigh");
    }
    // Custom Pi provider model: no built-in effort selector.
    return [];
  }
  if (!model) return ["low", "medium", "high"] as const;
  if (codexMaxModels.has(model)) return effortLevels;
  if (codexEffortModels.has(model)) return ["low", "medium", "high", "xhigh"] as const;
  if (grokXhighModels.has(model)) return ["low", "medium", "high", "xhigh"] as const;
  if (grokEffortModels.has(model)) return ["low", "medium", "high"] as const;
  if (geminiEffortModels.has(model)) {
    return geminiXhighModels.has(model) ? (["low", "medium", "high", "xhigh"] as const) : (["low", "medium", "high"] as const);
  }
  if (xhighModels.has(model)) return effortLevels;
  return effortLevels.filter((e) => e !== "xhigh");
}

/** Return the default effort level label for a given model. */
export function defaultEffortForModel(model: string, tool?: string): string {
  if (tool === "gemini-agy") return "high";
  if (codexLowDefaultModels.has(model)) return "low";
  if (codexXhighDefaultModels.has(model)) return "xhigh";
  if (codexEffortModels.has(model)) return "medium";
  if (geminiHighDefaultModels.has(model)) return "high";
  if (geminiEffortModels.has(model)) return "medium";
  if (claudeMediumDefaultModels.has(model)) return "medium";
  return defaultXhighModels.has(model) ? "xhigh" : "high";
}
