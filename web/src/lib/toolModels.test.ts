import { describe, expect, it } from "vitest";
import {
  defaultEffortForModel,
  defaultModelForTool,
  effortLevelsForModel,
  modelsForTool,
  sessionEffortLevelsForModel,
} from "./toolModels";

describe("toolModels — Opus 5 / effort defaults", () => {
  it("lists claude-opus-5 as a claude model", () => {
    expect(modelsForTool("claude")).toContain("claude-opus-5");
  });

  it("lists claude-opus-4-8 as a claude model", () => {
    expect(modelsForTool("claude")).toContain("claude-opus-4-8");
  });

  it("lists the Fable models, newest first, as claude models", () => {
    const models = modelsForTool("claude");
    expect(models).toContain("claude-fable-5-2");
    expect(models).toContain("claude-fable-5-1");
    expect(models).toContain("claude-fable-5");
    // The list is the dropdown order, and every other family in it runs
    // newest to oldest. Pin the adjacency so a later Fable lands above 5.1
    // rather than at the bottom of the list.
    expect(models.indexOf("claude-fable-5-1")).toBe(
      models.indexOf("claude-fable-5") - 1,
    );
    expect(models.indexOf("claude-fable-5-2")).toBe(
      models.indexOf("claude-fable-5-1") - 1,
    );
    // The fable alias sits directly above the family it resolves into,
    // like opus and sonnet.
    expect(models.indexOf("fable")).toBe(models.indexOf("claude-fable-5-2") - 1);
  });

  it("Fable 5, 5.1 and 5.2 support xhigh and max but default to high", () => {
    for (const m of ["fable", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5"]) {
      expect(effortLevelsForModel(m)).toContain("xhigh");
      expect(effortLevelsForModel(m)).toContain("max");
      expect(defaultEffortForModel(m)).toBe("high");
    }
  });

  it("lists claude-opus-5-6 directly below the opus alias and above claude-opus-5-5", () => {
    const models = modelsForTool("claude");
    expect(models).toContain("claude-opus-5-6");
    expect(models).toContain("claude-opus-5-5");
    expect(models.indexOf("claude-opus-5-6")).toBe(models.indexOf("opus") + 1);
    expect(models.indexOf("claude-opus-5-6")).toBe(models.indexOf("claude-opus-5-5") - 1);
    expect(models.indexOf("claude-opus-5-5")).toBe(models.indexOf("claude-opus-5") - 1);
  });

  it("Opus 5.6 and Opus 5.5 support xhigh and max and default to medium", () => {
    // https://platform.claude.com/docs/en/build-with-claude/effort (fetched
    // 2026-12-22): Opus 5.6 and Opus 5.5 support all five levels and default
    // to medium.
    for (const m of ["claude-opus-5-6", "claude-opus-5-5"]) {
      expect(effortLevelsForModel(m)).toEqual(["low", "medium", "high", "xhigh", "max"]);
      expect(defaultEffortForModel(m)).toBe("medium");
    }
  });

  it("Opus 5 supports xhigh and max but defaults to high", () => {
    expect(effortLevelsForModel("claude-opus-5")).toContain("xhigh");
    expect(effortLevelsForModel("claude-opus-5")).toContain("max");
    expect(defaultEffortForModel("claude-opus-5")).toBe("high");
  });

  it("Opus 4.8 supports xhigh but defaults to high", () => {
    expect(effortLevelsForModel("claude-opus-4-8")).toContain("xhigh");
    expect(defaultEffortForModel("claude-opus-4-8")).toBe("high");
  });

  it("Opus 4.7 defaults to xhigh", () => {
    expect(effortLevelsForModel("claude-opus-4-7")).toContain("xhigh");
    expect(defaultEffortForModel("claude-opus-4-7")).toBe("xhigh");
  });

  it("Opus 4.6 has no xhigh and defaults to high", () => {
    expect(effortLevelsForModel("claude-opus-4-6")).not.toContain("xhigh");
    expect(defaultEffortForModel("claude-opus-4-6")).toBe("high");
  });

  it("opus alias is treated as Opus 5.6: supports xhigh, defaults to medium", () => {
    // claude CLI 2.1.354 resolves "opus" to claude-opus-5-6.
    expect(effortLevelsForModel("opus")).toContain("xhigh");
    expect(defaultEffortForModel("opus")).toBe("medium");
  });

  it("haiku alias is treated as Haiku 5.5: full ladder, defaults to medium", () => {
    // claude CLI 2.1.321+ resolves "haiku" to claude-haiku-5-5.
    for (const m of ["haiku", "claude-haiku-5-5"]) {
      expect(effortLevelsForModel(m)).toEqual(["low", "medium", "high", "xhigh", "max"]);
      expect(defaultEffortForModel(m)).toBe("medium");
    }
    const models = modelsForTool("claude");
    expect(models.indexOf("claude-haiku-5-5")).toBe(models.indexOf("haiku") + 1);
  });

  it("sonnet alias is treated as Sonnet 5.6: full ladder, defaults to medium", () => {
    // claude CLI 2.1.354 resolves "sonnet" to claude-sonnet-5-6.
    expect(effortLevelsForModel("sonnet")).toEqual(["low", "medium", "high", "xhigh", "max"]);
    expect(defaultEffortForModel("sonnet")).toBe("medium");
  });

  it("lists claude-sonnet-5-6 directly below the sonnet alias and above claude-sonnet-5-5", () => {
    const models = modelsForTool("claude");
    expect(models).toContain("claude-sonnet-5-6");
    expect(models.indexOf("claude-sonnet-5-6")).toBe(models.indexOf("sonnet") + 1);
    expect(models.indexOf("claude-sonnet-5-6")).toBe(models.indexOf("claude-sonnet-5-5") - 1);
    expect(models.indexOf("claude-sonnet-5-5")).toBe(models.indexOf("claude-sonnet-5") - 1);
  });

  it("Sonnet 5.6 supports all five levels and defaults to medium", () => {
    // https://platform.claude.com/docs/en/models/sonnet-5-6/overview
    // (fetched 2026-12-22): default effort medium; full low..max ladder.
    expect(effortLevelsForModel("claude-sonnet-5-6")).toEqual(["low", "medium", "high", "xhigh", "max"]);
    expect(defaultEffortForModel("claude-sonnet-5-6")).toBe("medium");
  });

  it("Sonnet 5.5 supports all five levels and defaults to high", () => {
    // https://platform.claude.com/docs/en/models/sonnet-5-5/overview
    // (fetched 2026-09-29): default effort high; the effort doc lists
    // xhigh and max for Sonnet 5.5.
    expect(effortLevelsForModel("claude-sonnet-5-5")).toEqual(["low", "medium", "high", "xhigh", "max"]);
    expect(defaultEffortForModel("claude-sonnet-5-5")).toBe("high");
  });

  it("lists claude-sonnet-5 as a claude model", () => {
    expect(modelsForTool("claude")).toContain("claude-sonnet-5");
  });

  it("Sonnet 5 supports xhigh and max but defaults to high", () => {
    expect(effortLevelsForModel("claude-sonnet-5")).toContain("xhigh");
    expect(effortLevelsForModel("claude-sonnet-5")).toContain("max");
    expect(defaultEffortForModel("claude-sonnet-5")).toBe("high");
  });

  it("lists claude-sonnet-4-6 as a claude model", () => {
    expect(modelsForTool("claude")).toContain("claude-sonnet-4-6");
  });

  it("Sonnet 4.6 has no xhigh, supports max, and defaults to high", () => {
    expect(effortLevelsForModel("claude-sonnet-4-6")).not.toContain("xhigh");
    expect(effortLevelsForModel("claude-sonnet-4-6")).toContain("max");
    expect(defaultEffortForModel("claude-sonnet-4-6")).toBe("high");
  });

  it("codex models before gpt-5.6 support xhigh and omit max; gpt-5.5 defaults to xhigh", () => {
    // codex CLI 0.159.2 models_cache.json: gpt-5.5 default_reasoning_level
    // is xhigh (gone from the 0.164.0 cache; kept as-is); gpt-5.4 and older
    // are no longer in the cache.
    expect(effortLevelsForModel("gpt-5.5")).toContain("xhigh");
    expect(effortLevelsForModel("gpt-5.5")).not.toContain("max");
    expect(defaultEffortForModel("gpt-5.5")).toBe("xhigh");
    expect(defaultEffortForModel("gpt-5.4")).toBe("medium");
  });

  it("lists exactly the public codex models, newest first, and defaults to gpt-6.3-astra", () => {
    // codex CLI 0.177.3 models_cache.json, visibility "list" plus previously
    // listed models kept for existing agents — gpt-reserve and
    // codex-auto-review are hidden and stay out. Order follows the cache's
    // priority: gpt-6.2-sol, gpt-6.3-astra, gpt-6.2-astra, gpt-6.1-terra,
    // gpt-6.1-sol, gpt-6-astra, gpt-6-sol, gpt-6-luna (followed by the
    // gpt-5.6 family and trailing gpt-5.5 and older kept for existing agents).
    expect(modelsForTool("codex")).toEqual([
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
    ]);
    expect(defaultModelForTool("codex")).toBe("gpt-6.3-astra");
  });

  it("gpt-6.3-astra and the gpt-6.2, gpt-6.1 and gpt-6 families support xhigh and max; astra and 6.1-terra default to low", () => {
    // codex CLI 0.177.3 models_cache.json default_reasoning_level.
    for (const m of ["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-6-luna"]) {
      expect(effortLevelsForModel(m)).toEqual(["low", "medium", "high", "xhigh", "max"]);
    }
    expect(defaultEffortForModel("gpt-6.3-astra")).toBe("low");
    expect(defaultEffortForModel("gpt-6.2-sol")).toBe("medium");
    expect(defaultEffortForModel("gpt-6.2-astra")).toBe("low");
    expect(defaultEffortForModel("gpt-6.1-sol")).toBe("medium");
    expect(defaultEffortForModel("gpt-6.1-terra")).toBe("low");
    expect(defaultEffortForModel("gpt-6-sol")).toBe("medium");
    expect(defaultEffortForModel("gpt-6-astra")).toBe("low");
    expect(defaultEffortForModel("gpt-6-luna")).toBe("medium");
  });

  it("offers only the safe effort ladder for the CLI-default model", () => {
    expect(effortLevelsForModel("")).toEqual(["low", "medium", "high"]);
  });

  it("still lists the gpt-5.6 family", () => {
    expect(modelsForTool("codex")).toContain("gpt-5.6-sol");
    expect(modelsForTool("codex")).toContain("gpt-5.6-terra");
    expect(modelsForTool("codex")).toContain("gpt-5.6-luna");
  });

  it("gpt-5.6 family supports xhigh and max", () => {
    for (const m of ["gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"]) {
      expect(effortLevelsForModel(m)).toContain("xhigh");
      expect(effortLevelsForModel(m)).toContain("max");
    }
  });

  it("the gpt-5.6 family defaults to medium (codex CLI 0.167.0)", () => {
    expect(defaultEffortForModel("gpt-5.6-sol")).toBe("medium");
    expect(defaultEffortForModel("gpt-5.6-terra")).toBe("medium");
    expect(defaultEffortForModel("gpt-5.6-luna")).toBe("medium");
  });

  it("lists both grok models, newest first", () => {
    expect(modelsForTool("grok")).toEqual(["grok-4.7", "grok-4.7-build-fast", "grok-4.6", "grok-4.5"]);
    expect(defaultModelForTool("grok")).toBe("grok-4.7");
  });

  it("grok-4.7 / 4.7-build-fast / 4.6 offer xhigh but not max, and default to high", () => {
    for (const m of ["grok-4.7", "grok-4.7-build-fast", "grok-4.6"]) {
      expect(effortLevelsForModel(m)).toEqual(["low", "medium", "high", "xhigh"]);
      expect(defaultEffortForModel(m)).toBe("high");
    }
  });

  it("grok-4.5 offers only low/medium/high and defaults to high", () => {
    expect(effortLevelsForModel("grok-4.5")).not.toContain("xhigh");
    expect(effortLevelsForModel("grok-4.5")).not.toContain("max");
    expect(defaultEffortForModel("grok-4.5")).toBe("high");
  });

  it("pi lists Anthropic + Gemini models; carbon, argon, and flash use low/medium/high, default medium", () => {
    expect(modelsForTool("pi")).toContain("claude-sonnet-5-6");
    expect(modelsForTool("pi")).toContain("claude-opus-5-6");
    expect(modelsForTool("pi")).toContain("gemini-4-argon");
    expect(defaultModelForTool("pi")).toBe("claude-sonnet-5-6");
    for (const m of ["gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash"]) {
      expect(effortLevelsForModel(m, "pi")).toEqual(["low", "medium", "high"]);
      expect(defaultEffortForModel(m, "pi")).toBe("medium");
    }
    expect(effortLevelsForModel("flash", "pi")).toEqual(["low", "medium", "high"]);
  });

  it("gemini-4-hydrogen, gemini-4-neon, and gemini-helium support xhigh on pi and default to high", () => {
    for (const m of ["gemini-4-hydrogen", "gemini-4-neon", "gemini-helium"]) {
      expect(effortLevelsForModel(m, "pi")).toEqual(["low", "medium", "high", "xhigh"]);
      expect(defaultEffortForModel(m, "pi")).toBe("high");
    }
  });

  it("Anthropic models on pi expose full low..max ladder for 4.7+/5.x and no xhigh for 4.6", () => {
    expect(effortLevelsForModel("claude-opus-5-6", "pi")).toEqual(["low", "medium", "high", "xhigh", "max"]);
    expect(effortLevelsForModel("claude-sonnet-5-6", "pi")).toEqual(["low", "medium", "high", "xhigh", "max"]);
    expect(effortLevelsForModel("claude-opus-4-6", "pi")).toEqual(["low", "medium", "high", "max"]);
    expect(effortLevelsForModel("custom-model-id", "pi")).toEqual([]);
  });
});

describe("sessionEffortLevelsForModel — ultra and persistent are session-only", () => {
  it("adds ultra for gpt-6.3-astra, the gpt-6.2 family, gpt-6.1-sol, gpt-6.1-terra, gpt-6-sol, gpt-6-astra, gpt-5.6-sol and gpt-5.6-terra; persistent for gpt-6.3-astra only", () => {
    expect(sessionEffortLevelsForModel("gpt-6.3-astra").slice(-3)).toEqual(["max", "ultra", "persistent"]);
    expect(sessionEffortLevelsForModel("gpt-6.2-sol").slice(-2)).toEqual(["max", "ultra"]);
    expect(sessionEffortLevelsForModel("gpt-6.2-astra").slice(-2)).toEqual(["max", "ultra"]);
    expect(sessionEffortLevelsForModel("gpt-6.1-sol").slice(-2)).toEqual(["max", "ultra"]);
    expect(sessionEffortLevelsForModel("gpt-6.1-terra").slice(-2)).toEqual(["max", "ultra"]);
    expect(sessionEffortLevelsForModel("gpt-6-sol")).toContain("ultra");
    expect(sessionEffortLevelsForModel("gpt-6-sol").slice(-2)).toEqual(["max", "ultra"]);
    expect(sessionEffortLevelsForModel("gpt-6-astra")).toContain("ultra");
    expect(sessionEffortLevelsForModel("gpt-6-astra").slice(-2)).toEqual(["max", "ultra"]);
    expect(sessionEffortLevelsForModel("gpt-5.6-sol")).toContain("ultra");
    expect(sessionEffortLevelsForModel("gpt-5.6-terra")).toContain("ultra");
    for (const m of ["gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-5.6-sol", "gpt-5.6-terra"]) {
      expect(sessionEffortLevelsForModel(m)).not.toContain("persistent");
    }
  });

  it("does not add ultra or persistent for gpt-6-luna, gpt-5.6-luna or other models", () => {
    for (const m of ["gpt-6-luna", "gpt-5.6-luna", "gpt-5.5", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5"]) {
      expect(sessionEffortLevelsForModel(m)).not.toContain("ultra");
      expect(sessionEffortLevelsForModel(m)).not.toContain("persistent");
    }
  });

  it("agent-facing effortLevelsForModel never offers ultra or persistent", () => {
    for (const m of ["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-astra", "gpt-5.6-sol", "gpt-5.6-terra"]) {
      expect(effortLevelsForModel(m)).not.toContain("ultra" as never);
      expect(effortLevelsForModel(m)).not.toContain("persistent" as never);
    }
  });
});

describe("toolModels — custom backends", () => {
  // The three custom-* backends point at an operator-supplied endpoint, so
  // kojo cannot know the model list: the UI has to fall back to free text.
  for (const tool of ["custom-claude", "custom-codex", "custom-bare"]) {
    it(`${tool} ships no preset models and no default`, () => {
      expect(modelsForTool(tool)).toEqual([]);
      expect(defaultModelForTool(tool)).toBe("");
    });
  }

  it("the pre-rename ids are gone from the table", () => {
    expect(modelsForTool("custom")).toEqual([]);
    expect(modelsForTool("llama.cpp")).toEqual([]);
  });
});

describe("gemini-agy", () => {
  it("offers low/medium/high only for bare family ids", () => {
    for (const m of ["", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5"]) {
      expect(effortLevelsForModel(m, "gemini-agy")).toEqual(["low", "medium", "high"]);
    }
    expect(effortLevelsForModel("gpt-oss-120b-medium", "gemini-agy")).toEqual([]);
    expect(effortLevelsForModel("gemini-4-hydrogen", "gemini-agy")).toEqual(["low", "medium", "high", "xhigh"]);
    expect(effortLevelsForModel("gemini-4-neon", "gemini-agy")).toEqual(["low", "medium", "high", "xhigh"]);
    expect(effortLevelsForModel("gemini-helium", "gemini-agy")).toEqual(["low", "medium", "high", "xhigh"]);
    // the claude backend's ladder is unaffected by the shared id
    expect(effortLevelsForModel("claude-opus-5-5")).toContain("max");
  });
});
