import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import { agentApi, type HatchIdentity } from "../../lib/agentApi";
import { ScheduleEditor } from "./ScheduleEditor";
import { api, type ServerInfo } from "../../lib/api";
import {
  modelsForTool,
  piModelsForProvider,
  supportsEffort,
  type EffortLevel,
  type PiProviderMode,
} from "../../lib/toolModels";
import { errMsg } from "../../lib/utils";
import { useCustomModels } from "./fields/useCustomModels";
import { CustomOpenCodeProviderField } from "./fields/CustomOpenCodeProviderField";
import { PersonaField } from "./fields/PersonaField";
import { ToolPicker } from "./fields/ToolPicker";
import { ModelPicker } from "./fields/ModelPicker";
import { EffortPicker } from "./fields/EffortPicker";
import { WorkDirInput } from "./fields/WorkDirInput";
import { useAvatarImageProviders } from "./useAvatarImageProviders";
import { PageHeader } from "../ui/PageHeader";
import { SectionCard } from "../ui/SectionCard";
import { Field } from "../ui/Field";
import { Input } from "../ui/Input";
import { Select } from "../ui/Select";
import { Textarea } from "../ui/Textarea";
import { Button } from "../ui/Button";
import { Banner } from "../ui/Banner";
import { useT } from "../../lib/i18n";
import { isLocalOpenCodeBaseURL, usesCustomBaseURL } from "./agentSettingsPayload";
import {
  TONE_AUTO,
  TONE_MODEL_DEFAULT,
  builtinTemplates,
  listCustomTemplates,
  resolveTonePersona,
  buildTaskPersonaPrompt,
  type PersonaTemplate,
} from "../../lib/personaTemplates";

type GenPhase = "idle" | "persona" | "name" | "avatar" | "all-name" | "all-avatar" | "hatch";

type CreateMode = "task" | "persona" | "hatch";

export function AgentCreate() {
  const t = useT();
  const navigate = useNavigate();
  const [info, setInfo] = useState<ServerInfo>();
  const [name, setName] = useState("");
  const [persona, setPersona] = useState("");
  // ── Task-first mode state ──
  const [mode, setMode] = useState<CreateMode>("task");
  const [mission, setMission] = useState("");
  const [tone, setTone] = useState(TONE_AUTO);
  const [toneHint, setToneHint] = useState("");
  // The AI-derived persona for tone=auto; editable by the user.
  const [autoPersona, setAutoPersona] = useState("");
  const [customTemplates, setCustomTemplates] = useState<PersonaTemplate[]>([]);
  // ── Hatch mode state ──
  const [hatchRole, setHatchRole] = useState("");
  const [hatchHint, setHatchHint] = useState("");
  // Set once a preview was generated; the persona below is then editable
  // and the reviewed draft is what /hatch creates.
  const [hatchIdentity, setHatchIdentity] = useState<HatchIdentity | null>(null);
  const [hatchPersona, setHatchPersona] = useState("");
  // Role + hint the current draft was generated from; editing either
  // makes the draft stale (its persona/motif describe the old role).
  const [hatchDraftSource, setHatchDraftSource] = useState("");
  // True once the user typed a name: previews keep it instead of letting
  // the generator pick ("おまかせ" is an empty name field).
  const [nameFixed, setNameFixed] = useState(false);
  const [model, setModel] = useState("sonnet");
  const [effort, setEffort] = useState<EffortLevel | "">("");
  const [tool, setTool] = useState("claude");
  const [piProvider, setPiProvider] = useState<PiProviderMode>("anthropic");
  const [customBaseURL, setCustomBaseURL] = useState("http://localhost:8080");
  const [customAPIKey, setCustomAPIKey] = useState("");
  const [customNoAuth, setCustomNoAuth] = useState(false);
  const [thinkingMode, setThinkingMode] = useState("");
  const [workDir, setWorkDir] = useState("");
  // cronExpr starts as the default "*/30 * * * *" only for ScheduleEditor's
  // initial visual state. Until the user actually touches the editor we send
  // `cronExpr: undefined` on POST so the server picks the per-agent offset
  // default — without this every newly-created agent would land on :00/:30
  // and bunch up at the same minute.
  const [cronExpr, setCronExpr] = useState("*/30 * * * *");
  const [cronExprDirty, setCronExprDirty] = useState(false);
  // -1 = no timeout: the default for new agents.
  const [timeoutMinutes, setTimeoutMinutes] = useState(-1);
  const [resumeIdleMinutes, setResumeIdleMinutes] = useState(0);
  const [backgroundMaxMinutes, setBackgroundMaxMinutes] = useState(0);
  const [threadIdleMinutes, setThreadIdleMinutes] = useState(0);
  const [silentStart, setSilentStart] = useState("");
  const [silentEnd, setSilentEnd] = useState("");
  const [cronMessage, setCronMessage] = useState("");
  const [genPrompt, setGenPrompt] = useState("");
  const [avatarPrompt, setAvatarPrompt] = useState("");
  const [avatarWarning, setAvatarWarning] = useState("");
  const [personaPrompt, setPersonaPrompt] = useState("");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  // Avatar state
  const [avatarTempPath, setAvatarTempPath] = useState("");
  const [avatarPreviewUrl, setAvatarPreviewUrl] = useState("");
  const [avatarFile, setAvatarFile] = useState<File | null>(null);
  const fileRef = useRef<HTMLInputElement>(null);
  const blobUrlRef = useRef("");
  const avatarTempPathRef = useRef("");
  const mountedRef = useRef(true);

  // Generation state — single discriminated phase
  const [genPhase, setGenPhase] = useState<GenPhase>("idle");

  const isGenerating = genPhase !== "idle";
  const avatarProviders = useAvatarImageProviders();

  useEffect(() => {
    api.info().then(setInfo).catch(console.error);
    // Best-effort: the picker degrades to built-ins when the list fails.
    listCustomTemplates().then(setCustomTemplates).catch(console.error);
  }, []);

  const isPiCustom = tool === "pi" && piProvider === "custom";
  const isCustomClaude = tool === "custom-claude" || tool === "custom";
  const isKeyOptionalCustom = tool === "custom-bare" || tool === "custom-codex" || tool === "llama.cpp" ||
    (isPiCustom && isLocalOpenCodeBaseURL(customBaseURL));
  useEffect(() => {
    if (!isCustomClaude) setCustomNoAuth(false);
  }, [isCustomClaude]);

  const customNoAuthEnabled = isCustomClaude && customNoAuth;
  const customModelDiscoveryReady =
    !!customBaseURL.trim() &&
    (isKeyOptionalCustom || !!customAPIKey.trim() || customNoAuthEnabled);
  const {
    needsCustomURL,
    customModels,
    status: customModelsStatus,
    error: customModelsError,
    errorCode: customModelsErrorCode,
  } = useCustomModels(
    tool,
    customBaseURL,
    setModel,
    {
      ...(customAPIKey ? { apiKey: customAPIKey } : customNoAuthEnabled ? { apiKey: "" } : {}),
      enabled: customModelDiscoveryReady,
    },
  );

  const usesCustomURL = usesCustomBaseURL(tool, isPiCustom ? (customBaseURL || "custom") : "");

  const templates = [...builtinTemplates(), ...customTemplates];

  // The persona that will be sent on create for the current mode/tone.
  const effectivePersona =
    mode === "persona" ? persona : resolveTonePersona(tone, autoPersona, templates);

  // Prompt material for name/avatar generation: persona when we have
  // one, else (task mode only) the task text — the model-default tone
  // has no persona but the task still describes the character. In
  // persona mode a stale mission from a tab switch must NOT leak in.
  const genMaterial =
    mode === "persona"
      ? persona.trim()
      : effectivePersona.trim() || mission.trim();

  const updateAvatarTempPath = (path: string) => {
    avatarTempPathRef.current = path;
    setAvatarTempPath(path);
  };

  // Release both local and server-side previews on unmount.
  useEffect(() => {
    // React StrictMode performs a development-only setup/cleanup/setup cycle.
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (blobUrlRef.current) URL.revokeObjectURL(blobUrlRef.current);
      if (avatarTempPathRef.current) {
        void agentApi.discardAvatarPreview(avatarTempPathRef.current).catch(() => {});
      }
    };
  }, []);

  const revokePreview = () => {
    if (blobUrlRef.current) {
      URL.revokeObjectURL(blobUrlRef.current);
      blobUrlRef.current = "";
    }
  };

  const handleGeneratePersona = async () => {
    if (!personaPrompt.trim()) {
      setError(t("create.personaPromptRequired"));
      return;
    }
    setGenPhase("persona");
    setError("");
    try {
      const result = await agentApi.generatePersona(
        persona.trim(),
        personaPrompt.trim(),
      );
      setPersona(result.persona);
      setPersonaPrompt("");
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setGenPhase("idle");
    }
  };

  // Derives a persona from the task description (tone = auto).
  // Always generates from scratch — "generate again" means a fresh
  // attempt, not a refinement drift on the previous output.
  const handleGenerateTonePersona = async () => {
    if (!mission.trim()) {
      setError(t("create.taskRequired"));
      return;
    }
    setGenPhase("persona");
    setError("");
    try {
      const result = await agentApi.generatePersona(
        "",
        buildTaskPersonaPrompt(mission, toneHint),
      );
      setAutoPersona(result.persona);
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setGenPhase("idle");
    }
  };

  const handleGenerateName = async () => {
    if (!genMaterial) {
      setError(t("create.taskOrPersonaRequired"));
      return;
    }
    setGenPhase("name");
    setError("");
    try {
      const result = await agentApi.generateName(
        genMaterial,
        genPrompt.trim(),
      );
      setName(result.name);
      return result.name;
    } catch (err) {
      setError(errMsg(err));
      return null;
    } finally {
      setGenPhase("idle");
    }
  };

  const handleGenerateAvatar = async (nameOverride?: string) => {
    const n = nameOverride || name.trim();
    if (!genMaterial) {
      setError(t("create.taskOrPersonaRequired"));
      return;
    }
    setGenPhase("avatar");
    setError("");
    try {
      const result = await agentApi.generateAvatar(
        genMaterial,
        n,
        avatarPrompt.trim(),
        avatarTempPath || undefined,
        avatarProviders.providerForRequest,
        !avatarPreviewUrl,
      );
      if (!mountedRef.current) {
        void agentApi.discardAvatarPreview(result.avatarPath).catch(() => {});
        return;
      }
      revokePreview();
      updateAvatarTempPath(result.avatarPath);
      setAvatarPreviewUrl(agentApi.previewAvatarUrl(result.avatarPath));
      setAvatarFile(null);
      setAvatarWarning(result.warning ?? "");
    } catch (err) {
      // The server keeps previousPath on regeneration failure, so retain the
      // working preview instead of replacing it with an empty state.
      setError(errMsg(err));
    } finally {
      setGenPhase("idle");
    }
  };

  const handleGenerateAll = async () => {
    if (!genMaterial) {
      setError(t("create.taskOrPersonaRequired"));
      return;
    }
    setError("");

    // Name
    setGenPhase("all-name");
    let generatedName: string | null = null;
    try {
      const result = await agentApi.generateName(
        genMaterial,
        genPrompt.trim(),
      );
      generatedName = result.name;
      setName(result.name);
    } catch (err) {
      setError(errMsg(err));
      setGenPhase("idle");
      return;
    }

    // Avatar
    setGenPhase("all-avatar");
    try {
      const result = await agentApi.generateAvatar(
        genMaterial,
        generatedName,
        avatarPrompt.trim(),
        avatarTempPath || undefined,
        avatarProviders.providerForRequest,
        !avatarPreviewUrl,
      );
      if (!mountedRef.current) {
        void agentApi.discardAvatarPreview(result.avatarPath).catch(() => {});
        return;
      }
      revokePreview();
      updateAvatarTempPath(result.avatarPath);
      setAvatarPreviewUrl(agentApi.previewAvatarUrl(result.avatarPath));
      setAvatarFile(null);
      setAvatarWarning(result.warning ?? "");
    } catch (err) {
      setError(errMsg(err));
    }
    setGenPhase("idle");
  };

  // Replaces the current preview with a freshly generated temp avatar.
  const adoptGeneratedAvatar = (path: string, warning?: string) => {
    revokePreview();
    updateAvatarTempPath(path);
    setAvatarPreviewUrl(agentApi.previewAvatarUrl(path));
    setAvatarFile(null);
    setAvatarWarning(warning ?? "");
  };

  const hatchSourceKey = `${hatchRole.trim()}\u0000${hatchHint.trim()}`;
  const hatchDraftStale = !!hatchIdentity && hatchDraftSource !== hatchSourceKey;

  const handleHatchPreview = async () => {
    if (!hatchRole.trim()) {
      setError(t("create.hatchRoleRequired"));
      return;
    }
    setGenPhase("hatch");
    setError("");
    try {
      const result = await agentApi.hatchPreview({
        role: hatchRole.trim(),
        name: nameFixed ? name.trim() || undefined : undefined,
        hint: hatchHint.trim() || undefined,
        provider: avatarProviders.providerForRequest,
      });
      if (!mountedRef.current) {
        if (result.avatar?.avatarPath) {
          void agentApi.discardAvatarPreview(result.avatar.avatarPath).catch(() => {});
        }
        return;
      }
      setName(result.name);
      setHatchIdentity(result.identity);
      setHatchPersona(result.persona);
      setHatchDraftSource(hatchSourceKey);
      if (result.avatar?.avatarPath) {
        if (avatarTempPathRef.current) {
          void agentApi.discardAvatarPreview(avatarTempPathRef.current).catch(() => {});
        }
        adoptGeneratedAvatar(result.avatar.avatarPath, result.avatar.warning);
      }
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setGenPhase("idle");
    }
  };

  const handleRegenSprite = async () => {
    if (!hatchIdentity || !name.trim()) return;
    setGenPhase("avatar");
    setError("");
    try {
      const result = await agentApi.hatchSprite({
        name: name.trim(),
        motif: hatchIdentity.spriteMotif || hatchIdentity.motif,
        spriteDetail: hatchIdentity.spriteDetail || undefined,
        provider: avatarProviders.providerForRequest,
        previousPath: avatarTempPath || undefined,
      });
      if (!mountedRef.current) {
        void agentApi.discardAvatarPreview(result.avatarPath).catch(() => {});
        return;
      }
      adoptGeneratedAvatar(result.avatarPath, result.warning);
    } catch (err) {
      // The server keeps previousPath on failure; keep showing it.
      setError(errMsg(err));
    } finally {
      setGenPhase("idle");
    }
  };

  const handleAvatarClick = () => {
    if (isGenerating) return;
    fileRef.current?.click();
  };

  const handleAvatarFileChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;
    if (avatarTempPathRef.current) {
      void agentApi.discardAvatarPreview(avatarTempPathRef.current).catch(() => {});
    }
    revokePreview();
    setAvatarFile(file);
    const url = URL.createObjectURL(file);
    blobUrlRef.current = url;
    setAvatarPreviewUrl(url);
    updateAvatarTempPath("");
    setAvatarWarning("");
    e.target.value = "";
  };

  const baseConfig = () => ({
    model,
    effort: supportsEffort(tool) && !isPiCustom && effort ? effort : undefined,
    tool,
    customBaseURL: usesCustomURL ? customBaseURL : undefined,
    customApiKey: usesCustomURL && customAPIKey.trim() ? customAPIKey.trim() : undefined,
    thinkingMode: tool === "custom-bare" && thinkingMode ? thinkingMode : undefined,
    workDir: workDir.trim() || undefined,
    cronExpr: cronExprDirty ? cronExpr : undefined,
    timeoutMinutes,
    resumeIdleMinutes: resumeIdleMinutes || undefined,
    backgroundMaxMinutes: backgroundMaxMinutes || undefined,
    threadIdleMinutes: threadIdleMinutes !== 0 ? threadIdleMinutes : undefined,
    silentStart: silentStart || undefined,
    silentEnd: silentEnd || undefined,
    cronMessage: cronMessage.trim() || undefined,
  });

  const handleHatchCreate = async () => {
    if (!hatchRole.trim()) {
      setError(t("create.hatchRoleRequired"));
      return;
    }
    if (hatchDraftStale) {
      setError(t("create.hatchDraftStale"));
      return;
    }
    const draftPersona = hatchIdentity ? hatchPersona.trim() : "";
    if (draftPersona && !name.trim()) {
      setError(t("settings.nameRequired"));
      return;
    }
    setLoading(true);
    setError("");
    try {
      const sentPath = avatarTempPath;
      const res = await agentApi.hatch({
        ...baseConfig(),
        role: hatchRole.trim(),
        hint: hatchHint.trim() || undefined,
        name: name.trim() || undefined,
        persona: draftPersona || undefined,
        motif: draftPersona ? hatchIdentity?.motif : undefined,
        spriteMotif: draftPersona ? hatchIdentity?.spriteMotif : undefined,
        spriteDetail: draftPersona ? hatchIdentity?.spriteDetail : undefined,
        avatarPath: sentPath || undefined,
        // A manually chosen file is uploaded below instead.
        skipAvatar: !!avatarFile,
        provider: avatarProviders.providerForRequest,
      });
      // The server consumes (or discards) the submitted preview.
      if (sentPath) updateAvatarTempPath("");
      const warnings = [...(res.warnings ?? [])];
      if (avatarFile) {
        try {
          await agentApi.uploadAvatar(res.agent.id, avatarFile);
        } catch (err) {
          warnings.push(`avatar upload: ${errMsg(err)}`);
        }
      }
      if (warnings.length) {
        // The agent exists; the thumbnail can be retried from settings.
        alert(t("create.hatchWarnings", { warnings: warnings.join("\n") }));
      }
      navigate(`/agents/${res.agent.id}`, { replace: true });
    } catch (err) {
      setError(errMsg(err));
      setLoading(false);
    }
  };

  const handleCreate = async () => {
    if (mode === "hatch") {
      await handleHatchCreate();
      return;
    }
    if (!name.trim()) {
      setError(t("settings.nameRequired"));
      return;
    }
    if (mode === "task") {
      if (!mission.trim()) {
        setError(t("create.taskRequired"));
        return;
      }
      if (tone === TONE_AUTO && !autoPersona.trim()) {
        setError(t("create.tonePersonaRequired"));
        return;
      }
    }
    setLoading(true);
    setError("");
    try {
      const agent = await agentApi.create({
        name: name.trim(),
        persona: effectivePersona.trim(),
        mission: mode === "task" ? mission.trim() : undefined,
        ...baseConfig(),
      });

      // Upload avatar (best-effort — agent is already created)
      try {
        if (avatarTempPath) {
          await agentApi.uploadGeneratedAvatar(agent.id, avatarTempPath);
          updateAvatarTempPath("");
        } else if (avatarFile) {
          await agentApi.uploadAvatar(agent.id, avatarFile);
        }
      } catch {
        // Avatar upload failed but agent was created — navigate anyway
      }

      navigate(`/agents/${agent.id}`, { replace: true });
    } catch (err) {
      setError(errMsg(err));
      setLoading(false);
    }
  };

  const genStatusText =
    genPhase === "hatch"
      ? t("create.hatching")
      : genPhase === "persona"
      ? t("create.generatingPersona")
      : genPhase === "all-name" || genPhase === "name"
        ? t("create.generatingName")
        : genPhase === "all-avatar" || genPhase === "avatar"
          ? t("create.generatingAvatar")
          : "";

  return (
    <div className="h-full overflow-y-auto bg-app text-ink">
      <PageHeader title={t("create.newAgent")} onBack={() => navigate("/")} hideBackAtLg />

      <main className="mx-auto max-w-[560px] space-y-6 px-4 py-6">
        {/* ── Identity ── */}
        <SectionCard id="identity" title={t("settings.sec.identity")}>
          <div className="space-y-5">
            {/* Mode switch: task-first (default) vs classic persona-first */}
            <div className="flex rounded-lg border border-hairline bg-raised p-0.5" role="tablist">
              {(["task", "persona", "hatch"] as const).map((m) => (
                <button
                  key={m}
                  type="button"
                  role="tab"
                  aria-selected={mode === m}
                  onClick={() => setMode(m)}
                  className={`flex-1 rounded-md px-3 py-1.5 text-sm transition-colors ${
                    mode === m ? "bg-app text-ink" : "text-ink-faint hover:text-ink"
                  }`}
                >
                  {m === "task" ? t("create.tabTask") : m === "persona" ? t("create.tabPersona") : t("create.tabHatch")}
                </button>
              ))}
            </div>

            {mode === "hatch" ? (
              <>
                <Field label={t("create.hatchRoleLabel")} help={t("create.hatchRoleHelp")}>
                  <Textarea
                    value={hatchRole}
                    onChange={(e) => setHatchRole(e.target.value)}
                    placeholder={t("create.hatchRolePlaceholder")}
                    rows={4}
                  />
                </Field>
                <div className="flex gap-2">
                  <Input
                    aria-label={t("create.hatchHintPlaceholder")}
                    value={hatchHint}
                    onChange={(e) => setHatchHint(e.target.value)}
                    placeholder={t("create.hatchHintPlaceholder")}
                    className="flex-1"
                  />
                  <Button
                    onClick={handleHatchPreview}
                    disabled={isGenerating || loading || !hatchRole.trim() || !avatarProviders.loaded}
                    className="flex shrink-0 items-center gap-1"
                  >
                    {genPhase === "hatch" ? (
                      <span className="animate-spin">↻</span>
                    ) : (
                      <>✨ {hatchIdentity ? t("create.hatchPreviewAgain") : t("create.hatchPreview")}</>
                    )}
                  </Button>
                </div>
                {genPhase === "hatch" && (
                  <div className="text-[12px] text-ink-faint">{t("create.hatching")}</div>
                )}
                {hatchDraftStale && <Banner tone="warn">{t("create.hatchDraftStale")}</Banner>}
                {hatchIdentity ? (
                  <Field label={t("create.hatchPersonaLabel")} help={t("create.hatchPersonaHelp")}>
                    <Textarea
                      value={hatchPersona}
                      onChange={(e) => setHatchPersona(e.target.value)}
                      rows={10}
                    />
                  </Field>
                ) : (
                  <div className="text-[12px] text-ink-faint">{t("create.hatchDirectHelp")}</div>
                )}
                {hatchIdentity?.motif && (
                  <div className="text-[12px] text-ink-faint">
                    {t("create.hatchMotif", { motif: hatchIdentity.motif })}
                  </div>
                )}
              </>
            ) : mode === "task" ? (
              <>
                <Field label={t("create.taskLabel")} help={t("create.taskHelp")}>
                  <Textarea
                    value={mission}
                    onChange={(e) => setMission(e.target.value)}
                    placeholder={t("create.taskPlaceholder")}
                    rows={4}
                  />
                </Field>

                <Field label={t("create.tone")}>
                  <Select value={tone} onChange={(e) => setTone(e.target.value)}>
                    <option value={TONE_AUTO}>{t("create.toneAuto")}</option>
                    <option value={TONE_MODEL_DEFAULT}>{t("create.toneModelDefault")}</option>
                    {templates.map((tpl) => (
                      <option key={tpl.id} value={tpl.id}>
                        {tpl.name}
                      </option>
                    ))}
                  </Select>
                </Field>

                {tone === TONE_AUTO && (
                  <div className="space-y-2">
                    <div className="flex gap-2">
                      <Input
                        aria-label={t("create.toneHintPlaceholder")}
                        value={toneHint}
                        onChange={(e) => setToneHint(e.target.value)}
                        placeholder={t("create.toneHintPlaceholder")}
                        className="flex-1"
                      />
                      <Button
                        onClick={handleGenerateTonePersona}
                        disabled={isGenerating || !mission.trim()}
                        className="flex shrink-0 items-center gap-1"
                      >
                        {genPhase === "persona" ? (
                          <span className="animate-spin">↻</span>
                        ) : (
                          <>✨ {t("create.toneGenerate")}</>
                        )}
                      </Button>
                    </div>
                    {autoPersona && (
                      <Field label={t("create.tonePreview")}>
                        <Textarea
                          value={autoPersona}
                          onChange={(e) => setAutoPersona(e.target.value)}
                          rows={6}
                        />
                      </Field>
                    )}
                  </div>
                )}

                {tone !== TONE_AUTO && tone !== TONE_MODEL_DEFAULT && effectivePersona && (
                  <Field label={t("create.tonePreviewTemplate")}>
                    <div className="max-h-40 overflow-y-auto whitespace-pre-wrap rounded-lg border border-hairline bg-raised px-3 py-2 text-sm text-ink-faint">
                      {effectivePersona}
                    </div>
                  </Field>
                )}
              </>
            ) : (
              <PersonaField
                persona={persona}
                setPersona={setPersona}
                textareaRows={5}
                textareaPlaceholder={t("create.personaPlaceholder")}
                personaPrompt={personaPrompt}
                setPersonaPrompt={setPersonaPrompt}
                promptPlaceholder={t("create.personaPromptPlaceholder")}
                busy={isGenerating}
                spinning={genPhase === "persona"}
                onGenerate={handleGeneratePersona}
              />
            )}

            {/* Avatar + Name + Hint */}
            <div className="flex gap-4">
              {/* Avatar preview */}
              <div className="relative shrink-0">
                <button
                  type="button"
                  onClick={handleAvatarClick}
                  disabled={isGenerating}
                  className={`flex h-24 w-24 items-center justify-center overflow-hidden border border-hairline bg-raised transition-colors hover:border-ink-faint disabled:cursor-not-allowed disabled:opacity-60 ${
                    mode === "hatch" ? "rounded-xl bg-white" : "rounded-full"
                  }`}
                  title={t("create.uploadAvatarTitle")}
                >
                  {avatarPreviewUrl ? (
                    <img
                      src={avatarPreviewUrl}
                      alt={t("create.avatarAlt")}
                      className="h-full w-full object-cover"
                      style={mode === "hatch" ? { imageRendering: "pixelated" } : undefined}
                    />
                  ) : (
                    <svg
                      className="h-7 w-7 text-ink-faint"
                      fill="none"
                      viewBox="0 0 24 24"
                      stroke="currentColor"
                      strokeWidth={1.5}
                    >
                      <path
                        strokeLinecap="round"
                        strokeLinejoin="round"
                        d="M15.75 6a3.75 3.75 0 1 1-7.5 0 3.75 3.75 0 0 1 7.5 0ZM4.501 20.118a7.5 7.5 0 0 1 14.998 0A17.933 17.933 0 0 1 12 21.75c-2.676 0-5.216-.584-7.499-1.632Z"
                      />
                    </svg>
                  )}
                </button>
                {/* Re-generate avatar only */}
                {avatarPreviewUrl && (
                  <button
                    type="button"
                    onClick={() => (mode === "hatch" ? handleRegenSprite() : handleGenerateAvatar())}
                    disabled={
                      isGenerating || !name.trim() || !avatarProviders.loaded ||
                      (mode === "hatch" ? !hatchIdentity : !genMaterial)
                    }
                    className="absolute -bottom-1 -right-1 flex h-6 w-6 items-center justify-center rounded-full border border-hairline bg-raised text-xs transition-colors hover:bg-hover disabled:opacity-40"
                    title={t("create.regenAvatarTitle")}
                  >
                    {genPhase === "avatar" ? <span className="animate-spin">↻</span> : "✨"}
                  </button>
                )}
                <input
                  ref={fileRef}
                  type="file"
                  accept="image/*"
                  onChange={handleAvatarFileChange}
                  className="hidden"
                />
              </div>

              {/* Name + Hint */}
              <div className="flex-1 space-y-2">
                <Field label={t("dash.name")}>
                  <div className="flex gap-2">
                    <Input
                      value={name}
                      onChange={(e) => {
                        setName(e.target.value);
                        setNameFixed(e.target.value.trim() !== "");
                      }}
                      placeholder={mode === "hatch" ? t("create.hatchNamePlaceholder") : t("dash.name")}
                      className="flex-1"
                    />
                    {mode !== "hatch" && (
                    <Button
                      onClick={() => handleGenerateName()}
                      disabled={isGenerating || !genMaterial}
                      title={t("create.genNameTitle")}
                      className="shrink-0"
                    >
                      {genPhase === "name" ? (
                        <span className="inline-block animate-spin">↻</span>
                      ) : (
                        "✨"
                      )}
                    </Button>
                    )}
                  </div>
                </Field>
                {mode !== "hatch" && (
                <Input
                  aria-label={t("create.genHintAria")}
                  value={genPrompt}
                  onChange={(e) => setGenPrompt(e.target.value)}
                  placeholder={t("create.genHintPlaceholder")}
                />
                )}
              </div>
            </div>

            {mode !== "hatch" && (
            <Field label={t("create.avatarPromptLabel")} help={t("create.avatarPromptHelp")}>
              <Textarea
                value={avatarPrompt}
                onChange={(e) => setAvatarPrompt(e.target.value)}
                placeholder={t("create.avatarPromptPlaceholder")}
                rows={3}
              />
            </Field>
            )}

            {avatarProviders.error ? (
              <Banner tone="warn">{t("create.avatarProviderStatusError")}</Banner>
            ) : avatarProviders.available.length > 1 ? (
              <Field label={t("create.avatarProviderLabel")}>
                <Select
                  value={avatarProviders.selected}
                  onChange={(e) => avatarProviders.setSelected(e.target.value as "gemini" | "openai")}
                >
                  <option value="openai">OpenAI — GPT Image 2</option>
                  <option value="gemini">Google — Nano Banana Pro</option>
                </Select>
              </Field>
            ) : avatarProviders.loaded && avatarProviders.available.length === 1 ? (
              <div className="text-[12px] text-ink-faint">
                {t("create.avatarProviderAuto", {
                  provider: avatarProviders.available[0] === "openai" ? "OpenAI — GPT Image 2" : "Google — Nano Banana Pro",
                })}
              </div>
            ) : avatarProviders.loaded ? (
              <Banner tone="warn">{t("create.avatarProviderMissing")}</Banner>
            ) : null}

            {avatarWarning && <Banner tone="warn">{t("create.avatarFallback", { error: avatarWarning })}</Banner>}

            {/* Generate All / Avatar only (the hatch tab has its own preview) */}
            {mode !== "hatch" && (
            <div className="flex gap-2">
              <Button
                onClick={handleGenerateAll}
                disabled={isGenerating || !genMaterial || !avatarProviders.loaded}
                className="flex flex-1 items-center justify-center gap-2"
              >
                {genPhase.startsWith("all-") ? (
                  <>
                    <span className="animate-spin">↻</span>
                    {genStatusText}
                  </>
                ) : (
                  <>✨ {t("create.nameAndAvatar")}</>
                )}
              </Button>
              <Button
                onClick={() => handleGenerateAvatar()}
                disabled={isGenerating || !genMaterial || !name.trim() || !avatarProviders.loaded}
                className="flex items-center justify-center gap-2"
                title={!name.trim() ? t("create.setNameFirst") : t("create.genAvatarOnly")}
              >
                {genPhase === "avatar" ? (
                  <>
                    <span className="animate-spin">↻</span>
                    {t("create.avatarProgress")}
                  </>
                ) : (
                  <>✨ {t("create.avatar")}</>
                )}
              </Button>
            </div>
            )}
          </div>
        </SectionCard>

        {/* ── Model & Tools ── */}
        <SectionCard id="model" title={t("settings.sec.model")}>
          <div className="space-y-4">
            <ToolPicker
              tool={tool}
              setTool={setTool}
              setModel={setModel}
              effort={effort}
              setEffort={setEffort}
              piProvider={piProvider}
              setPiProvider={setPiProvider}
              setCustomBaseURL={setCustomBaseURL}
              // `tools` is optional: /api/v1/info serves a version-only view to
              // non-Owner principals, so indexing it unguarded crashes the
              // whole picker instead of just leaving the buttons enabled.
              isDisabled={(toolName) =>
                info?.tools ? !(info.tools[toolName]?.available || info.agentBackends?.[toolName]) : false
              }
            />

            {usesCustomURL && (
              <div className="space-y-4">
                {isPiCustom ? (
                  <CustomOpenCodeProviderField baseURL={customBaseURL} setBaseURL={setCustomBaseURL} />
                ) : (
                  <Field label={t("create.apiBaseUrl")} help={t("settings.customBaseUrlHelp")}>
                    <Input
                      mono
                      value={customBaseURL}
                      onChange={(e) => setCustomBaseURL(e.target.value)}
                      placeholder="http://localhost:8080"
                    />
                  </Field>
                )}
                <Field label={t("settings.customApiKey")} help={t(isPiCustom ? "settings.customOpenCodeApiKeyHelp" : "settings.customApiKeyHelp")}>
                  <Input
                    mono
                    type="password"
                    autoComplete="new-password"
                    value={customAPIKey}
                    onChange={(e) => {
                      setCustomAPIKey(e.target.value);
                      if (e.target.value) setCustomNoAuth(false);
                    }}
                    disabled={customNoAuthEnabled}
                    placeholder={isPiCustom ? "sk-…" : "sk-unsloth-…"}
                  />
                </Field>
                {isCustomClaude && (
                  <label className="flex items-center gap-2 text-[12px] text-ink-dim">
                    <input
                      type="checkbox"
                      checked={customNoAuth}
                      disabled={!!customAPIKey.trim()}
                      onChange={(e) => setCustomNoAuth(e.target.checked)}
                    />
                    {t("settings.customNoAuth")}
                  </label>
                )}
              </div>
            )}

            <ModelPicker
              model={model}
              tool={tool}
              setModel={setModel}
              effort={effort}
              setEffort={setEffort}
              models={
                tool === "pi"
                  ? isPiCustom
                    ? needsCustomURL
                      ? customModels
                      : []
                    : piModelsForProvider(piProvider)
                  : needsCustomURL
                    ? customModels
                    : modelsForTool(tool)
              }
              disabled={needsCustomURL && customModelsStatus !== "success" && customModelsStatus !== "error"}
            />

            {needsCustomURL && customModelsStatus === "idle" && (
              <p className="text-[12px] text-ink-faint">
                {t(isKeyOptionalCustom
                  ? "settings.customModelURLPrerequisite"
                  : "settings.customModelPrerequisites")}
              </p>
            )}
            {needsCustomURL && customModelsStatus === "loading" && (
              <p className="text-[12px] text-ink-faint">
                {t("settings.customModelLoading")}
              </p>
            )}
            {needsCustomURL && customModelsStatus === "error" && (
              <p className="text-[12px] text-lamp-warn">
                {customModelsErrorCode === "no_models"
                  ? t("settings.customModelNoModels")
                  : t("settings.customModelError", { error: customModelsError })}
              </p>
            )}

            {!isPiCustom && <EffortPicker tool={tool} effort={effort} setEffort={setEffort} model={model} />}

            {tool === "custom-bare" && (
              <Field label={t("settings.thinking")}>
                <Select value={thinkingMode} onChange={(e) => setThinkingMode(e.target.value)}>
                  <option value="">{t("settings.thinkingAuto")}</option>
                  <option value="on">on</option>
                  <option value="off">off</option>
                </Select>
              </Field>
            )}

            <WorkDirInput workDir={workDir} setWorkDir={setWorkDir} />
          </div>
        </SectionCard>

        {/* ── Schedule ── */}
        <SectionCard id="schedule" title={t("settings.sec.schedule")}>
          <ScheduleEditor
            cronExpr={cronExpr}
            onCronExprChange={(v) => {
              setCronExpr(v);
              setCronExprDirty(true);
            }}
            timeoutMinutes={timeoutMinutes}
            onTimeoutChange={setTimeoutMinutes}
            resumeIdleMinutes={resumeIdleMinutes}
            onResumeIdleChange={setResumeIdleMinutes}
            backgroundMaxMinutes={backgroundMaxMinutes}
            onBackgroundMaxChange={setBackgroundMaxMinutes}
            threadIdleMinutes={threadIdleMinutes}
            onThreadIdleChange={setThreadIdleMinutes}
            tool={tool}
            silentStart={silentStart}
            silentEnd={silentEnd}
            onSilentStartChange={setSilentStart}
            onSilentEndChange={setSilentEnd}
            cronMessage={cronMessage}
            onCronMessageChange={setCronMessage}
          />
        </SectionCard>

        {error && <Banner tone="error">{error}</Banner>}

        {/* Primary action — sticky above the fold on mobile. */}
        <div className="sticky bottom-0 -mx-4 border-t border-hairline bg-app/90 px-4 py-3 backdrop-blur sm:static sm:mx-0 sm:border-0 sm:bg-transparent sm:p-0 sm:backdrop-blur-none">
          <Button
            variant="primary"
            onClick={handleCreate}
            disabled={
              loading || (mode === "hatch" ? !hatchRole.trim() : !name.trim()) ||
              (needsCustomURL && (customModelsStatus === "idle" || customModelsStatus === "loading"))
            }
            className="w-full py-3"
          >
            {loading
              ? mode === "hatch" ? t("create.hatching") : t("dash.creating")
              : mode === "hatch" ? t("create.hatchCreate") : t("create.createAgent")}
          </Button>
        </div>
      </main>
    </div>
  );
}
