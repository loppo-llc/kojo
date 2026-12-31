import {
  HARNESS_ORDER,
  defaultModelForTool,
  defaultPiModelForProvider,
  effortLevelsForModel,
  harnessForTool,
  harnessSupportsCustomEndpoint,
  isCustomEndpointVariant,
  type EffortLevel,
  type HarnessId,
  type PiProviderMode,
} from "../../../lib/toolModels";
import { Field } from "../../ui/Field";
import { useT } from "../../../lib/i18n";

const HARNESS_LABELS: Record<HarnessId, string> = {
  claude: "Claude Code",
  codex: "Codex",
  grok: "Grok",
  pi: "Pi (API)",
  "gemini-agy": "Antigravity",
  "custom-bare": "Direct HTTP",
};

const PI_PROVIDERS: readonly { id: PiProviderMode; label: string }[] = [
  { id: "anthropic", label: "Anthropic API" },
  { id: "google", label: "Google Gemini API" },
  { id: "custom", label: "Custom Provider" },
];

/**
 * Step 1 of the "Harness -> Model -> Effort" model settings flow.
 *
 * Groups the underlying kojo tool ids into 6 clear harnesses:
 *   - Claude Code (`claude` / `custom-claude` via custom-endpoint toggle)
 *   - Codex       (`codex` / `custom-codex` via custom-endpoint toggle)
 *   - Grok        (`grok`)
 *   - Pi (API)    (`pi` with Anthropic / Google Gemini / Custom Provider sub-selector)
 *   - Antigravity (`gemini-agy`)
 *   - Direct HTTP (`custom-bare`)
 */
export function ToolPicker({
  tool,
  setTool,
  setModel,
  effort,
  setEffort,
  piProvider,
  setPiProvider,
  setCustomBaseURL,
  isDisabled,
}: {
  tool: string;
  setTool: (t: string) => void;
  setModel: (m: string) => void;
  effort: EffortLevel | "";
  setEffort: (e: EffortLevel | "") => void;
  piProvider: PiProviderMode;
  setPiProvider: (p: PiProviderMode) => void;
  setCustomBaseURL: (u: string) => void;
  isDisabled?: (t: string) => boolean;
}) {
  const t = useT();
  const harness = harnessForTool(tool);
  const customEndpoint = isCustomEndpointVariant(tool);

  const selectHarness = (next: HarnessId) => {
    if (next === harness) return;
    setTool(next);
    if (next === "custom-bare") {
      setModel("");
      setEffort("");
      return;
    }
    if (next === "pi") {
      const nextProvider: PiProviderMode = "anthropic";
      setPiProvider(nextProvider);
      setCustomBaseURL("");
      const m = defaultPiModelForProvider(nextProvider);
      setModel(m);
      if (effort && !effortLevelsForModel(m, "pi").includes(effort)) setEffort("");
      return;
    }
    const m = defaultModelForTool(next);
    setModel(m);
    if (effort && !effortLevelsForModel(m, next).includes(effort)) setEffort("");
  };

  const toggleCustomEndpoint = (checked: boolean) => {
    if (harness !== "claude" && harness !== "codex") return;
    const nextTool = checked ? `custom-${harness}` : harness;
    setTool(nextTool);
    if (checked) {
      setModel("");
      setEffort("");
    } else {
      const m = defaultModelForTool(nextTool);
      setModel(m);
      if (effort && !effortLevelsForModel(m, nextTool).includes(effort)) setEffort("");
    }
  };

  const selectPiProvider = (next: PiProviderMode) => {
    if (next === piProvider) return;
    setPiProvider(next);
    if (next === "custom") {
      setModel("");
      setEffort("");
      // CustomOpenCodeProviderField auto-fills the first whitelisted preset.
      return;
    }
    setCustomBaseURL("");
    const m = defaultPiModelForProvider(next);
    setModel(m);
    if (effort && !effortLevelsForModel(m, "pi").includes(effort)) setEffort("");
  };

  const helpText =
    harness === "pi"
      ? piProvider === "custom"
        ? t("field.toolPiCustomHelp")
        : t("field.toolPiHelp")
      : harness === "gemini-agy"
        ? t("field.toolGeminiCliHelp")
        : undefined;

  return (
    <div className="space-y-3">
      <Field label={t("field.harness")} help={helpText}>
        <div className="flex flex-wrap gap-2">
          {HARNESS_ORDER.map((h) => {
            const selected = harness === h;
            const disabled = isDisabled ? isDisabled(h) : false;
            return (
              <button
                key={h}
                type="button"
                onClick={() => selectHarness(h)}
                disabled={disabled}
                className={`rounded-lg border px-3 py-2 text-[13px] font-medium transition-colors disabled:opacity-30 ${
                  selected
                    ? "border-copper bg-copper/15 text-copper-bright"
                    : "border-hairline bg-raised text-ink-dim hover:border-ink-faint hover:text-ink"
                }`}
              >
                {HARNESS_LABELS[h]}
              </button>
            );
          })}
        </div>
      </Field>

      {harnessSupportsCustomEndpoint(harness) && (
        <label className="flex items-center gap-2 text-[12px] text-ink-dim">
          <input
            type="checkbox"
            checked={customEndpoint}
            onChange={(e) => toggleCustomEndpoint(e.target.checked)}
          />
          {t("field.useCustomEndpoint")}
        </label>
      )}

      {harness === "pi" && (
        <Field label={t("field.piProvider")}>
          <div className="flex flex-wrap gap-2">
            {PI_PROVIDERS.map((p) => {
              const selected = piProvider === p.id;
              return (
                <button
                  key={p.id}
                  type="button"
                  onClick={() => selectPiProvider(p.id)}
                  className={`rounded-lg border px-3 py-1.5 text-[12px] transition-colors ${
                    selected
                      ? "border-copper bg-copper/15 text-copper-bright"
                      : "border-hairline bg-raised text-ink-dim hover:border-ink-faint hover:text-ink"
                  }`}
                >
                  {p.label}
                </button>
              );
            })}
          </div>
        </Field>
      )}
    </div>
  );
}
