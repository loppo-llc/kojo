/** Per-backend model whitelist and defaults. */

export interface ToolModelConfig {
  default: string;
  models: string[];
}

export const toolModels: Record<string, ToolModelConfig> = {
  claude: {
    default: "sonnet",
    models: ["sonnet", "claude-sonnet-5-5", "claude-sonnet-5", "claude-sonnet-4-6", "opus", "claude-opus-5-5", "claude-opus-5", "fable", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "haiku", "claude-haiku-5-5"],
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
  // gemini runs through OpenCode. Only concrete ids are listed; kojo maps
  // effort onto the model's thinkingLevel via an OpenCode variant it
  // defines for the concrete id (see geminiEffortModels below).
  "gemini-api": {
    default: "gemini-4-argon",
    models: ["gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash"],
  },
  // gemini-agy runs the Antigravity CLI (agy) signed in with the operator's
  // Google account. Ids are agy model slugs (`agy models`, agy 1.5.12);
  // "" leaves the choice to agy's default (gemini-4-argon on a paid
  // account). agy lists each family per effort level (gemini-4-argon-high,
  // ...); kojo offers the bare id plus the effort selector instead. The list
  // is the paid tier's; a free account only gets gemini-3.8-flash and
  // gpt-oss-120b-medium.
  "gemini-agy": {
    default: "",
    models: ["gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5", "gpt-oss-120b-medium"],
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
  // custom-opencode: OpenCode against a whitelisted OpenAI-compatible
  // provider; the model id is free text.
  "custom-opencode": {
    default: "",
    models: [],
  },
};

/** Return the default model for a given tool. */
export function defaultModelForTool(tool: string): string {
  return toolModels[tool]?.default ?? "sonnet";
}

/** Return available models for a given tool. */
export function modelsForTool(tool: string): string[] {
  return toolModels[tool]?.models ?? [];
}

/** Effort levels shared by Claude/Grok. Codex models before gpt-5.6 omit "max". */
export const effortLevels = ["low", "medium", "high", "xhigh", "max"] as const;
export type EffortLevel = (typeof effortLevels)[number];

/**
 * Models that support the xhigh effort level. Anthropic's effort doc
 * (https://platform.claude.com/docs/en/build-with-claude/effort, fetched
 * 2026-09-29) lists xhigh for Fable 5.1 / Fable 5 / Opus 5.5 / Opus 5 /
 * Opus 4.8 / Opus 4.7 / Sonnet 5.5 / Sonnet 5, and Fable 5.2 (2026-11-09)
 * keeps the full ladder. The "sonnet" alias resolves to Sonnet 5 (claude CLI
 * up to 2.1.282) or Sonnet 5.5 (2.1.284+) on the Anthropic API; both support
 * xhigh. "fable" is claude CLI 2.1.321's alias for claude-fable-5-2. Haiku
 * 5.5 takes low through max, and 2.1.321 resolves "haiku" to it.
 */
const xhighModels = new Set(["opus", "sonnet", "fable", "haiku", "claude-haiku-5-5", "claude-sonnet-5-5", "claude-sonnet-5", "claude-opus-5-5", "claude-opus-5", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5", "claude-opus-4-8", "claude-opus-4-7"]);
const codexEffortModels = new Set(toolModels.codex.models);
// codex CLI 0.177.3 models_cache.json: gpt-6.3-astra, the gpt-6.2 family
// (sol, astra), the gpt-6.1 family (sol, terra), the gpt-6 family
// (sol, astra, luna) and the gpt-5.6 family advertise low/medium/high/xhigh/max
// (all of them except gpt-6-luna and gpt-5.6-luna also list "ultra", and
// gpt-6.3-astra also lists "persistent"; kojo's per-agent effort scale doesn't
// model either). Older gpt-5.x models stop at xhigh.
// Keep in sync with agent.go codexMaxEffortModels.
const codexMaxModels = new Set(["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"]);
// codex CLI 0.177.3 models_cache.json default_reasoning_level: gpt-6.3-astra,
// gpt-6.2-astra, gpt-6.1-terra and gpt-6-astra default to "low" (the
// low-default set has shifted between the astra models, gpt-5.6-sol and the
// gpt-6.1 family across CLI releases; re-check the cache on each update).
// gpt-5.5 (no longer in the cache; last seen in 0.159.2) is the one codex model
// that defaults to "xhigh". Every other codex model, including gpt-6.2-sol and
// gpt-6.1-sol, defaults to "medium". Models missing from the cache (gpt-5.4 and
// older) keep "medium".
const codexLowDefaultModels = new Set(["gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6-astra"]);
const codexXhighDefaultModels = new Set(["gpt-5.5"]);
// Claude models whose API default effort is "medium" rather than "high":
// https://platform.claude.com/docs/en/models/opus-5-5/overview (fetched
// 2026-09-23) — Opus 5.5 is the first Claude model to default to medium.
// The "opus" alias resolves to claude-opus-5-5 from claude CLI 2.1.321.
// Haiku 5.5 also defaults to medium (claude-api skill models.md, CLI
// 2.1.321), and the same CLI resolves "haiku" to claude-haiku-5-5.
const claudeMediumDefaultModels = new Set(["opus", "claude-opus-5-5", "haiku", "claude-haiku-5-5"]);
// grok CLI 1.0.40 models_cache.json: grok-4.7, grok-4.7-build-fast and
// grok-4.6 list efforts [xhigh,high,medium,low]; grok-4.5 lists
// [high,medium,low]. None advertises "max". Keep in sync with agent.go
// grokEffortModels / xhighModels.
const grokEffortModels = new Set(toolModels.grok.models);
// Gemini thinkingLevel ladder: low/medium/high, API default medium;
// gemini-4-neon and gemini-4-hydrogen default to high. Their xhigh is
// offered only on agy (agy 1.5.12 lists gemini-4-neon-xhigh and
// gemini-4-hydrogen-xhigh): OpenCode, behind gemini-api,
// rejects thinkingLevel xhigh. Keep in sync with backend_opencode.go
// geminiHighDefaultModels and backend_agy.go agyXhighModels.
// "flash" is the legacy gemini-cli alias for gemini-3.8-flash; the backend
// resolves it before picking the variant. Keep in sync with
// internal/agent/backend_opencode.go geminiEffortModels.
const agyEffortModels = new Set(["", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5"]);
const geminiEffortModels = new Set([...toolModels["gemini-api"].models, "flash"]);
const geminiHighDefaultModels = new Set(["gemini-4-neon", "gemini-4-hydrogen"]);
const agyXhighModels = new Set(["gemini-4-neon", "gemini-4-hydrogen"]);
const grokXhighModels = new Set(["grok-4.7", "grok-4.7-build-fast", "grok-4.6"]);

/**
 * Models whose default effort is xhigh (rather than high).
 * Opus 5 / 4.8 and the Fable models (5, 5.1, 5.2) support xhigh and max but
 * default to high; only Opus 4.7 defaults to xhigh (and Opus 5.5, with the
 * "opus" alias that now resolves to it, to medium, see
 * claudeMediumDefaultModels). grok-4.7 / grok-4.7-build-fast / grok-4.6
 * advertise low/medium/high/xhigh and grok-4.5 low/medium/high; all carry
 * reasoning_effort "high" as the CLI default, so none is listed here.
 */
const defaultXhighModels = new Set(["claude-opus-4-7"]);

/** Tools whose per-turn effort the server's auto-effort classifier can
 * drive (internal/agent/auto_effort.go toolSupportsAutoEffort). */
export function supportsAutoEffort(tool: string): boolean {
  return tool === "claude" || tool === "grok" || tool === "gemini-api" || tool === "gemini-agy";
}

export function supportsEffort(tool: string): boolean {
  return tool === "claude" || tool === "grok" || tool === "codex" || tool === "gemini-api" || tool === "gemini-agy";
}

// codex CLI 0.177.3: gpt-6.3-astra, gpt-6.2-sol, gpt-6.2-astra, gpt-6.1-sol,
// gpt-6.1-terra, gpt-6-sol, gpt-6-astra, gpt-5.6-sol and gpt-5.6-terra
// additionally advertise the "ultra" reasoning level (multi-agent
// orchestration mode); gpt-6.3-astra also advertises "persistent" (keep working
// on long-running tasks); gpt-6-luna and gpt-5.6-luna stop at max. Both are
// different beasts from the plain effort ladder — long-running and expensive —
// so kojo's per-agent effort scale intentionally stops at "max"; ultra and
// persistent are offered ONLY as per-session choices in NewSession.
const codexUltraModels = new Set(["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-5.6-sol", "gpt-5.6-terra"]);
const codexPersistentModels = new Set(["gpt-6.3-astra"]);

/**
 * Effort levels offered when starting an ad-hoc session for the given
 * model: the model's regular ladder plus "ultra" / "persistent" where the
 * codex CLI advertises them. NOT used for agent settings.
 */
export function sessionEffortLevelsForModel(model: string, tool?: string): string[] {
  const levels: string[] = [...effortLevelsForModel(model, tool)];
  if (codexUltraModels.has(model)) levels.push("ultra");
  if (codexPersistentModels.has(model)) levels.push("persistent");
  return levels;
}

/** Return available effort levels for a given model. */
export function effortLevelsForModel(model: string, tool?: string): readonly EffortLevel[] {
  // agy takes --effort low/medium/high only for the bare family ids; it
  // rejects it for gpt-oss-120b-medium (effort is in the id).
  // whose ladder is low/medium/high. Keep in sync with agent.go
  // agyEffortModels.
  if (tool === "gemini-agy") {
    if (!agyEffortModels.has(model)) return [];
    return agyXhighModels.has(model) ? (["low", "medium", "high", "xhigh"] as const) : (["low", "medium", "high"] as const);
  }
  // With the CLI-default model, the concrete model (and therefore support
  // for xhigh/max) is not known. Offer only the common safe ladder; in
  // particular Codex drops max when no model id is available for gating.
  if (!model) return ["low", "medium", "high"] as const;
  if (codexMaxModels.has(model)) return effortLevels;
  if (codexEffortModels.has(model)) return ["low", "medium", "high", "xhigh"] as const;
  if (grokXhighModels.has(model)) return ["low", "medium", "high", "xhigh"] as const;
  if (grokEffortModels.has(model)) return ["low", "medium", "high"] as const;
  if (geminiEffortModels.has(model)) return ["low", "medium", "high"] as const;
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
