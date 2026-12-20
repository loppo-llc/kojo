import { useCallback, useEffect, useId, useRef, useState } from "react";
import {
  ttsApi,
  type GeminiVoice,
  type GeminiVoiceGender,
  type GeminiVoicePitch,
} from "../../lib/ttsApi";
import { errMsg } from "../../lib/utils";
import { useT } from "../../lib/i18n";
import { Banner } from "../ui/Banner";
import { Button } from "../ui/Button";
import { Field } from "../ui/Field";
import { Input } from "../ui/Input";
import { Select } from "../ui/Select";
import { Textarea } from "../ui/Textarea";

type StudioTab = "design" | "custom" | "library";

interface GeminiVoiceStudioProps {
  currentVoice: string;
  previewVoice: string | null;
  onSelectVoice: (voiceId: string) => void;
  onPreviewVoice: (voiceId: string) => void;
}

const COMMON_LANG_CODES = [
  "ja-JP",
  "en-US",
  "en-GB",
  "ko-KR",
  "zh-CN",
  "zh-TW",
  "fr-FR",
  "de-DE",
  "es-ES",
];

function genderBadge(gender?: string): { label: string; cls: string } | null {
  switch (gender) {
    case "female":
      return { label: "F", cls: "bg-lamp-err/20 text-lamp-err" };
    case "male":
      return { label: "M", cls: "bg-copper/20 text-copper-bright" };
    case "neutral":
      return { label: "N", cls: "bg-hover text-ink-dim" };
    default:
      return null;
  }
}

export function GeminiVoiceStudio({
  currentVoice,
  previewVoice,
  onSelectVoice,
  onPreviewVoice,
}: GeminiVoiceStudioProps) {
  const t = useT();
  const idPrefix = useId();
  const [open, setOpen] = useState(false);
  const [tab, setTab] = useState<StudioTab>("design");

  const currentVoiceRef = useRef(currentVoice);
  currentVoiceRef.current = currentVoice;

  // Voice Design state
  const [displayName, setDisplayName] = useState("");
  const [designGender, setDesignGender] = useState<"" | GeminiVoiceGender>("");
  const [designLang, setDesignLang] = useState("ja-JP");
  const [baseVoice, setBaseVoice] = useState("");
  const [prompt, setPrompt] = useState("");
  const [designing, setDesigning] = useState(false);
  const [designError, setDesignError] = useState("");
  const [createdVoice, setCreatedVoice] = useState<GeminiVoice | null>(null);

  // Custom voices (type=prompted) state
  const [customVoices, setCustomVoices] = useState<GeminiVoice[]>([]);
  const [customNextToken, setCustomNextToken] = useState("");
  const [customLoaded, setCustomLoaded] = useState(false);
  const [customLoading, setCustomLoading] = useState(false);
  const [customError, setCustomError] = useState("");
  const [deletingId, setDeletingId] = useState<string | null>(null);

  // Extended library (type=prebuilt) state
  const [libLang, setLibLang] = useState("ja-JP");
  const [libGender, setLibGender] = useState<"" | GeminiVoiceGender>("");
  const [libPitch, setLibPitch] = useState<"" | GeminiVoicePitch>("");
  const [libSearch, setLibSearch] = useState("");
  const [libVoices, setLibVoices] = useState<GeminiVoice[]>([]);
  const [libNextToken, setLibNextToken] = useState("");
  const [libLoaded, setLibLoaded] = useState(false);
  const [libLoading, setLibLoading] = useState(false);
  const [libError, setLibError] = useState("");

  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const customReqSeqRef = useRef(0);
  const libReqSeqRef = useRef(0);

  // Track active library filter snapshot so "Load more" sends identical
  // filter params with page_token (Gemini requires exact filter match).
  const activeLibQueryRef = useRef<{
    language_code?: string;
    gender?: GeminiVoiceGender;
    pitch?: GeminiVoicePitch;
    search?: string;
  }>({ language_code: "ja-JP" });

  const loadCustomVoices = useCallback(async (appendToken?: string) => {
    const seq = ++customReqSeqRef.current;
    setCustomLoading(true);
    setCustomError("");
    try {
      const res = await ttsApi.listVoices({
        type: "prompted",
        page_size: 50,
        page_token: appendToken || undefined,
      });
      if (!mountedRef.current || customReqSeqRef.current !== seq) return;
      setCustomVoices((prev) =>
        appendToken ? [...prev, ...res.voices] : res.voices,
      );
      setCustomNextToken(res.next_page_token ?? "");
      setCustomLoaded(true);
    } catch (err) {
      if (!mountedRef.current || customReqSeqRef.current !== seq) return;
      setCustomError(errMsg(err));
    } finally {
      if (mountedRef.current && customReqSeqRef.current === seq) {
        setCustomLoading(false);
      }
    }
  }, []);

  const loadLibraryVoices = useCallback(
    async (
      filters: {
        language_code?: string;
        gender?: GeminiVoiceGender;
        pitch?: GeminiVoicePitch;
        search?: string;
      },
      appendToken?: string,
    ) => {
      const seq = ++libReqSeqRef.current;
      setLibLoading(true);
      setLibError("");
      try {
        const res = await ttsApi.listVoices({
          type: "prebuilt",
          language_code: filters.language_code || undefined,
          gender: filters.gender || undefined,
          pitch: filters.pitch || undefined,
          search: filters.search || undefined,
          page_size: 30,
          page_token: appendToken || undefined,
        });
        if (!mountedRef.current || libReqSeqRef.current !== seq) return;
        activeLibQueryRef.current = filters;
        setLibVoices((prev) =>
          appendToken ? [...prev, ...res.voices] : res.voices,
        );
        setLibNextToken(res.next_page_token ?? "");
        setLibLoaded(true);
      } catch (err) {
        if (!mountedRef.current || libReqSeqRef.current !== seq) return;
        setLibError(errMsg(err));
      } finally {
        if (mountedRef.current && libReqSeqRef.current === seq) {
          setLibLoading(false);
        }
      }
    },
    [],
  );

  // Lazy-fetch the active tab the first time it becomes visible.
  // Stop auto-retrying after an error; the user can click Refresh/Search.
  useEffect(() => {
    if (!open) return;
    if (tab === "custom" && !customLoaded && !customLoading && !customError) {
      void loadCustomVoices();
    } else if (tab === "library" && !libLoaded && !libLoading && !libError) {
      void loadLibraryVoices({ language_code: libLang.trim() || undefined });
    }
  }, [
    open,
    tab,
    customLoaded,
    customLoading,
    customError,
    libLoaded,
    libLoading,
    libError,
    libLang,
    loadCustomVoices,
    loadLibraryVoices,
  ]);

  const handleDesign = async () => {
    const name = displayName.trim();
    const desc = prompt.trim();
    if (!name || !desc) return;
    setDesigning(true);
    setDesignError("");
    setCreatedVoice(null);
    try {
      const created = await ttsApi.designVoice({
        displayName: name,
        gender: designGender || undefined,
        languageCode: designLang.trim() || "ja-JP",
        prompt: desc,
        baseVoice: baseVoice.trim() || undefined,
      });
      if (!mountedRef.current) return;
      setCreatedVoice(created);
      onSelectVoice(created.id);
      // Prepend into the cached custom list if it has been loaded already.
      setCustomVoices((prev) =>
        customLoaded
          ? [created, ...prev.filter((v) => v.id !== created.id)]
          : prev,
      );
      // Auto-preview in Japanese (Gemini's create sample_audio is English-only).
      onPreviewVoice(created.id);
    } catch (err) {
      if (!mountedRef.current) return;
      setDesignError(errMsg(err));
    } finally {
      if (mountedRef.current) {
        setDesigning(false);
      }
    }
  };

  const handleDeleteCustom = async (v: GeminiVoice) => {
    const label = v.display_name || v.id;
    if (!window.confirm(t("settings.voiceStudio.deleteConfirm", { name: label, id: v.id }))) {
      return;
    }
    setDeletingId(v.id);
    setCustomError("");
    try {
      await ttsApi.deleteVoice(v.id);
      if (!mountedRef.current) return;
      setCustomVoices((prev) => prev.filter((item) => item.id !== v.id));
      if (currentVoiceRef.current === v.id) {
        onSelectVoice("");
      }
      if (createdVoice?.id === v.id) {
        setCreatedVoice(null);
      }
    } catch (err) {
      if (!mountedRef.current) return;
      setCustomError(errMsg(err));
    } finally {
      if (mountedRef.current) {
        setDeletingId(null);
      }
    }
  };

  const handleRemix = (voiceId: string) => {
    setBaseVoice(voiceId);
    setTab("design");
  };

  const triggerLibrarySearch = () => {
    void loadLibraryVoices({
      language_code: libLang.trim() || undefined,
      gender: libGender || undefined,
      pitch: libPitch || undefined,
      search: libSearch.trim() || undefined,
    });
  };

  const tabBtnCls = (active: boolean) =>
    `rounded-md px-2.5 py-1.5 text-[12px] font-medium transition-colors ${
      active
        ? "bg-copper/20 text-copper-bright ring-1 ring-copper/40"
        : "text-ink-dim hover:bg-hover hover:text-ink"
    }`;

  return (
    <details
      className="overflow-hidden rounded-[10px] border border-hairline bg-raised"
      onToggle={(e) => setOpen((e.currentTarget as HTMLDetailsElement).open)}
    >
      <summary className="cursor-pointer select-none px-3 py-2 text-[12px] text-ink-dim">
        {t("settings.voiceStudio.summary")}
      </summary>

      <div className="space-y-3 border-t border-hairline p-3">
        <div className="flex flex-wrap gap-1.5" role="tablist">
          <button
            type="button"
            role="tab"
            aria-selected={tab === "design"}
            className={tabBtnCls(tab === "design")}
            onClick={() => setTab("design")}
          >
            {t("settings.voiceStudio.tabDesign")}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={tab === "custom"}
            className={tabBtnCls(tab === "custom")}
            onClick={() => setTab("custom")}
          >
            {t("settings.voiceStudio.tabCustom")}
            {customLoaded ? ` (${customVoices.length})` : ""}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={tab === "library"}
            className={tabBtnCls(tab === "library")}
            onClick={() => setTab("library")}
          >
            {t("settings.voiceStudio.tabLibrary")}
          </button>
        </div>

        <datalist id="kojo-gemini-voice-langs">
          {COMMON_LANG_CODES.map((c) => (
            <option key={c} value={c} />
          ))}
        </datalist>

        {/* ── Tab 1: Voice Design ── */}
        {tab === "design" && (
          <div className="space-y-3">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
              <Field
                label={t("settings.voiceStudio.displayName")}
                htmlFor={`${idPrefix}-name`}
              >
                <Input
                  id={`${idPrefix}-name`}
                  value={displayName}
                  onChange={(e) => setDisplayName(e.target.value)}
                  placeholder={t("settings.voiceStudio.displayNamePlaceholder")}
                  maxLength={120}
                />
              </Field>
              <Field
                label={t("settings.voiceStudio.gender")}
                htmlFor={`${idPrefix}-gender`}
              >
                <Select
                  id={`${idPrefix}-gender`}
                  value={designGender}
                  onChange={(e) =>
                    setDesignGender(e.target.value as "" | GeminiVoiceGender)
                  }
                >
                  <option value="">{t("settings.voiceStudio.genderAny")}</option>
                  <option value="female">{t("settings.voiceStudio.genderFemale")}</option>
                  <option value="male">{t("settings.voiceStudio.genderMale")}</option>
                  <option value="neutral">{t("settings.voiceStudio.genderNeutral")}</option>
                </Select>
              </Field>
              <Field
                label={t("settings.voiceStudio.languageCode")}
                htmlFor={`${idPrefix}-lang`}
              >
                <Input
                  id={`${idPrefix}-lang`}
                  mono
                  list="kojo-gemini-voice-langs"
                  value={designLang}
                  onChange={(e) => setDesignLang(e.target.value)}
                  placeholder="ja-JP"
                  maxLength={32}
                />
              </Field>
            </div>

            <Field
              label={t("settings.voiceStudio.baseVoice")}
              htmlFor={`${idPrefix}-base`}
              action={
                currentVoice ? (
                  <button
                    type="button"
                    onClick={() => setBaseVoice(currentVoice)}
                    className="text-[12px] text-copper transition-colors hover:text-copper-bright"
                  >
                    {t("settings.voiceStudio.useCurrentVoice")}
                  </button>
                ) : undefined
              }
            >
              <Input
                id={`${idPrefix}-base`}
                mono
                value={baseVoice}
                onChange={(e) => setBaseVoice(e.target.value)}
                placeholder={t("settings.voiceStudio.baseVoicePlaceholder")}
                maxLength={128}
                spellCheck={false}
              />
            </Field>

            <Field
              label={t("settings.voiceStudio.prompt")}
              htmlFor={`${idPrefix}-prompt`}
            >
              <Textarea
                id={`${idPrefix}-prompt`}
                value={prompt}
                onChange={(e) => setPrompt(e.target.value)}
                placeholder={t("settings.voiceStudio.promptPlaceholder")}
                rows={4}
                maxLength={2000}
              />
            </Field>

            <div className="flex flex-wrap items-center gap-2">
              <Button
                type="button"
                variant="primary"
                onClick={handleDesign}
                disabled={designing || !displayName.trim() || !prompt.trim()}
              >
                {designing
                  ? t("settings.voiceStudio.designing")
                  : t("settings.voiceStudio.designButton")}
              </Button>
            </div>

            {designError && <Banner tone="error">{designError}</Banner>}

            {createdVoice && (
              <Banner
                tone="success"
                action={
                  <button
                    type="button"
                    onClick={() => onPreviewVoice(createdVoice.id)}
                    className="shrink-0 text-[12px] text-copper transition-colors hover:text-copper-bright"
                  >
                    {previewVoice === createdVoice.id
                      ? t("settings.playing")
                      : t("settings.preview")}
                  </button>
                }
              >
                {t("settings.voiceStudio.created", { id: createdVoice.id })}
              </Banner>
            )}
          </div>
        )}

        {/* ── Tab 2: Saved Custom Voices (type=prompted) ── */}
        {tab === "custom" && (
          <div className="space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <p className="text-[12px] text-ink-faint">
                {t("settings.voiceStudio.customNote")}
              </p>
              <Button
                type="button"
                onClick={() => void loadCustomVoices()}
                disabled={customLoading}
                className="shrink-0 px-2.5 py-1 text-[12px]"
              >
                {customLoading
                  ? t("settings.voiceStudio.loading")
                  : t("settings.voiceStudio.refresh")}
              </Button>
            </div>

            {customError && <Banner tone="error">{customError}</Banner>}

            {customLoading && customVoices.length === 0 ? (
              <p className="py-4 text-center text-[12px] text-ink-faint">
                {t("settings.voiceStudio.loading")}
              </p>
            ) : customVoices.length === 0 ? (
              <p className="py-4 text-center text-[12px] text-ink-faint">
                {t("settings.voiceStudio.emptyCustom")}
              </p>
            ) : (
              <div className="max-h-72 space-y-1.5 overflow-y-auto pr-1">
                {customVoices.map((v) => {
                  const badge = genderBadge(v.gender);
                  const selected = currentVoice === v.id;
                  return (
                    <div
                      key={v.id}
                      className={`rounded-lg border border-hairline bg-surface p-2.5 text-[12px] ${
                        selected ? "ring-1 ring-copper/60" : ""
                      }`}
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            {badge && (
                              <span
                                className={`inline-block w-4 rounded-sm text-center font-mono text-[10px] ${badge.cls}`}
                              >
                                {badge.label}
                              </span>
                            )}
                            <span className="font-medium text-ink">
                              {v.display_name || v.id}
                            </span>
                            <code className="text-[11px] text-ink-faint">
                              {v.id}
                            </code>
                            {v.language_code && (
                              <span className="rounded bg-raised px-1.5 py-0.5 font-mono text-[10px] text-ink-dim">
                                {v.language_code}
                              </span>
                            )}
                          </div>
                          {v.prompt && (
                            <p
                              className="mt-1 line-clamp-2 text-[11px] text-ink-dim"
                              title={v.prompt}
                            >
                              {v.prompt}
                            </p>
                          )}
                        </div>
                        <div className="flex shrink-0 items-center gap-1.5">
                          <Button
                            type="button"
                            onClick={() => onPreviewVoice(v.id)}
                            className="px-2 py-1 text-[11px]"
                            aria-label={`${t("settings.preview")} ${v.display_name || v.id}`}
                          >
                            {previewVoice === v.id ? "▶" : "▷"}
                          </Button>
                          <Button
                            type="button"
                            variant={selected ? "primary" : "secondary"}
                            onClick={() => onSelectVoice(v.id)}
                            className="px-2 py-1 text-[11px]"
                          >
                            {selected
                              ? t("settings.voiceStudio.selected")
                              : t("settings.voiceStudio.select")}
                          </Button>
                          <Button
                            type="button"
                            onClick={() => handleRemix(v.id)}
                            className="px-2 py-1 text-[11px]"
                          >
                            {t("settings.voiceStudio.remix")}
                          </Button>
                          <Button
                            type="button"
                            variant="danger"
                            disabled={deletingId === v.id}
                            onClick={() => void handleDeleteCustom(v)}
                            className="px-2 py-1 text-[11px]"
                          >
                            {deletingId === v.id
                              ? t("settings.voiceStudio.deleting")
                              : t("settings.voiceStudio.delete")}
                          </Button>
                        </div>
                      </div>
                    </div>
                  );
                })}
              </div>
            )}

            {customNextToken && (
              <div className="flex justify-center">
                <Button
                  type="button"
                  onClick={() => void loadCustomVoices(customNextToken)}
                  disabled={customLoading}
                  className="text-[12px]"
                >
                  {customLoading
                    ? t("settings.voiceStudio.loading")
                    : t("settings.voiceStudio.loadMore")}
                </Button>
              </div>
            )}
          </div>
        )}

        {/* ── Tab 3: Extended Voice Library (type=prebuilt) ── */}
        {tab === "library" && (
          <div className="space-y-2.5">
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-4">
              <Input
                mono
                list="kojo-gemini-voice-langs"
                value={libLang}
                onChange={(e) => setLibLang(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    triggerLibrarySearch();
                  }
                }}
                placeholder="ja-JP"
                aria-label={t("settings.voiceStudio.languageCode")}
              />
              <Select
                value={libGender}
                onChange={(e) =>
                  setLibGender(e.target.value as "" | GeminiVoiceGender)
                }
                aria-label={t("settings.voiceStudio.gender")}
              >
                <option value="">
                  {t("settings.voiceStudio.gender")}: {t("settings.voiceStudio.genderAny")}
                </option>
                <option value="female">{t("settings.voiceStudio.genderFemale")}</option>
                <option value="male">{t("settings.voiceStudio.genderMale")}</option>
                <option value="neutral">{t("settings.voiceStudio.genderNeutral")}</option>
              </Select>
              <Select
                value={libPitch}
                onChange={(e) =>
                  setLibPitch(e.target.value as "" | GeminiVoicePitch)
                }
                aria-label={t("settings.voiceStudio.pitch")}
              >
                <option value="">
                  {t("settings.voiceStudio.pitch")}: {t("settings.voiceStudio.pitchAny")}
                </option>
                <option value="high">{t("settings.voiceStudio.pitchHigh")}</option>
                <option value="medium">{t("settings.voiceStudio.pitchMedium")}</option>
                <option value="low">{t("settings.voiceStudio.pitchLow")}</option>
              </Select>
              <div className="flex gap-1.5">
                <Input
                  value={libSearch}
                  onChange={(e) => setLibSearch(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") {
                      e.preventDefault();
                      triggerLibrarySearch();
                    }
                  }}
                  placeholder={t("settings.voiceStudio.searchPlaceholder")}
                  maxLength={200}
                />
                <Button
                  type="button"
                  variant="primary"
                  onClick={triggerLibrarySearch}
                  disabled={libLoading}
                  className="shrink-0 px-3 text-[12px]"
                >
                  {t("settings.voiceStudio.searchButton")}
                </Button>
              </div>
            </div>

            {libError && <Banner tone="error">{libError}</Banner>}

            {libLoading && libVoices.length === 0 ? (
              <p className="py-4 text-center text-[12px] text-ink-faint">
                {t("settings.voiceStudio.loading")}
              </p>
            ) : libVoices.length === 0 ? (
              <p className="py-4 text-center text-[12px] text-ink-faint">
                {t("settings.voiceStudio.emptyLibrary")}
              </p>
            ) : (
              <div className="max-h-72 space-y-1.5 overflow-y-auto pr-1">
                {libVoices.map((v) => {
                  const badge = genderBadge(v.gender);
                  const selected = currentVoice === v.id;
                  return (
                    <div
                      key={v.id}
                      className={`rounded-lg border border-hairline bg-surface p-2.5 text-[12px] ${
                        selected ? "ring-1 ring-copper/60" : ""
                      }`}
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            {badge && (
                              <span
                                className={`inline-block w-4 rounded-sm text-center font-mono text-[10px] ${badge.cls}`}
                              >
                                {badge.label}
                              </span>
                            )}
                            <span className="font-medium text-ink">
                              {v.display_name || v.id}
                            </span>
                            <code className="text-[11px] text-ink-faint">
                              {v.id}
                            </code>
                            {v.pitch && (
                              <span className="rounded bg-raised px-1.5 py-0.5 font-mono text-[10px] text-ink-dim">
                                {v.pitch}
                              </span>
                            )}
                            {v.accent && (
                              <span className="text-[11px] text-ink-faint">
                                {v.accent}
                              </span>
                            )}
                          </div>
                          {v.description && (
                            <p className="mt-1 line-clamp-2 text-[11px] text-ink-dim">
                              {v.description}
                            </p>
                          )}
                        </div>
                        <div className="flex shrink-0 items-center gap-1.5">
                          <Button
                            type="button"
                            onClick={() => onPreviewVoice(v.id)}
                            className="px-2 py-1 text-[11px]"
                            aria-label={`${t("settings.preview")} ${v.display_name || v.id}`}
                          >
                            {previewVoice === v.id ? "▶" : "▷"}
                          </Button>
                          <Button
                            type="button"
                            variant={selected ? "primary" : "secondary"}
                            onClick={() => onSelectVoice(v.id)}
                            className="px-2 py-1 text-[11px]"
                          >
                            {selected
                              ? t("settings.voiceStudio.selected")
                              : t("settings.voiceStudio.select")}
                          </Button>
                          <Button
                            type="button"
                            onClick={() => handleRemix(v.id)}
                            className="px-2 py-1 text-[11px]"
                          >
                            {t("settings.voiceStudio.remix")}
                          </Button>
                        </div>
                      </div>
                    </div>
                  );
                })}
              </div>
            )}

            {libNextToken && (
              <div className="flex justify-center">
                <Button
                  type="button"
                  onClick={() =>
                    void loadLibraryVoices(
                      activeLibQueryRef.current,
                      libNextToken,
                    )
                  }
                  disabled={libLoading}
                  className="text-[12px]"
                >
                  {libLoading
                    ? t("settings.voiceStudio.loading")
                    : t("settings.voiceStudio.loadMore")}
                </Button>
              </div>
            )}
          </div>
        )}
      </div>
    </details>
  );
}
