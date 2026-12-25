import { useEffect, useRef, useState } from "react";
import { agentApi, type AvatarProvider } from "../../lib/agentApi";
import { errMsg } from "../../lib/utils";
import { useT } from "../../lib/i18n";
import { Field } from "../ui/Field";
import { Input } from "../ui/Input";
import { Button } from "../ui/Button";

interface SpritePreview {
  path: string;
  motif: string;
}

interface Props {
  agentId: string;
  // Another avatar operation (upload / portrait generation) is running.
  disabled: boolean;
  // No image provider configured, or the provider status is still loading.
  unavailable: boolean;
  // The agent is held on another peer: the server refuses generation there.
  remote: boolean;
  provider?: AvatarProvider;
  onBusyChange: (busy: boolean) => void;
  onApplied: () => void;
  onError: (msg: string) => void;
  // Hides the panel (unmounting it discards a pending preview).
  onClose?: () => void;
}

// AgentSpriteRegen draws a hatch-style pixel-art sprite for an existing
// agent: the motif comes from the saved persona.md unless one is typed,
// and the result is a preview the operator adopts or discards (unlike the
// portrait "Generate" button, which replaces the avatar immediately —
// pixel art is hit-and-miss enough to want a look first).
//
// Mount with key={agentId}: a pending preview belongs to one agent and is
// discarded on unmount.
// Whether a failed publish may have left the temp preview usable. Only a 400
// (path invalid, missing, or already consumed) or 404 (agent gone) is final;
// anything else — busy agent, auth, gateway hiccup, lost connection — keeps
// the preview for a retry. If the server did consume it (a save failure after
// validation), the retry comes back 400 and the preview is dropped then.
function publishLeftPreview(err: unknown): boolean {
  const m = /^(\d{3}):/.exec(err instanceof Error ? err.message : "");
  return !m || (m[1] !== "400" && m[1] !== "404");
}

export function AgentSpriteRegen({
  agentId,
  disabled,
  unavailable,
  remote,
  provider,
  onBusyChange,
  onApplied,
  onError,
  onClose,
}: Props) {
  const t = useT();
  const [motif, setMotif] = useState("");
  // English one-liner paired with the motif; dropped once the motif is edited.
  const [spriteDetail, setSpriteDetail] = useState("");
  const [preview, setPreview] = useState<SpritePreview | null>(null);
  const [busy, setBusy] = useState<"" | "generate" | "apply">("");
  const previewRef = useRef<string>("");
  const mountedRef = useRef(true);
  const onBusyChangeRef = useRef(onBusyChange);
  useEffect(() => {
    onBusyChangeRef.current = onBusyChange;
  }, [onBusyChange]);

  useEffect(() => {
    previewRef.current = preview?.path ?? "";
  }, [preview]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      // The parent outlives this keyed child (switching agents): an
      // in-flight request must not leave its avatar buttons disabled.
      onBusyChangeRef.current(false);
      if (previewRef.current) {
        void agentApi.discardAvatarPreview(previewRef.current).catch(() => {});
      }
    };
  }, []);

  const setBusyState = (b: "" | "generate" | "apply") => {
    setBusy(b);
    onBusyChange(b !== "");
  };

  const handleGenerate = async () => {
    setBusyState("generate");
    onError("");
    try {
      const result = await agentApi.agentHatchSprite(agentId, {
        motif: motif.trim() || undefined,
        spriteDetail: motif.trim() && spriteDetail ? spriteDetail : undefined,
        provider,
        previousPath: preview?.path,
      });
      if (!result.avatarPath) {
        throw new Error(t("settings.spriteNoPreview"));
      }
      if (!mountedRef.current) {
        // Left the page mid-generation: nobody will adopt this preview.
        void agentApi.discardAvatarPreview(result.avatarPath).catch(() => {});
        return;
      }
      // The server retired the previous preview after this one succeeded.
      setPreview({ path: result.avatarPath, motif: result.motif || result.spriteMotif || "" });
      // Keep the motif so "redraw" reuses it instead of re-deriving.
      setMotif(result.spriteMotif || result.motif || "");
      setSpriteDetail(result.spriteDetail || "");
    } catch (err) {
      // A failed (re)generation keeps the previous preview on the server.
      if (mountedRef.current) onError(errMsg(err));
    } finally {
      if (mountedRef.current) setBusyState("");
    }
  };

  const handleApply = async () => {
    if (!preview) return;
    // From here the publish request owns the temp file: an unmount must not
    // race it with a discard (the error path below discards explicitly).
    previewRef.current = "";
    setBusyState("apply");
    onError("");
    try {
      await agentApi.uploadGeneratedAvatar(agentId, preview.path);
      // After a switch to another agent the parent shows that agent now.
      if (mountedRef.current) onApplied();
      if (mountedRef.current) setPreview(null);
    } catch (err) {
      // Keep a still-usable preview for a retry instead of burning another
      // generation (see publishLeftPreview).
      const retryable = publishLeftPreview(err);
      if (mountedRef.current) {
        onError(errMsg(err));
        if (retryable) previewRef.current = preview.path;
        else setPreview(null);
      }
      if (!retryable || !mountedRef.current) {
        void agentApi.discardAvatarPreview(preview.path).catch(() => {});
      }
    } finally {
      if (mountedRef.current) setBusyState("");
    }
  };

  const handleDiscard = () => {
    if (!preview) return;
    void agentApi.discardAvatarPreview(preview.path).catch(() => {});
    setPreview(null);
  };

  const blocked = disabled || unavailable || remote || busy !== "";

  return (
    <div className="space-y-3 rounded-[10px] border border-hairline p-3">
      <div className="flex items-center justify-between gap-2">
        <div className="text-sm font-medium text-ink">{t("settings.spriteTitle")}</div>
        {onClose && (
          <button
            type="button"
            onClick={onClose}
            disabled={busy !== ""}
            aria-label={t("settings.spriteClose")}
            title={t("settings.spriteClose")}
            className="rounded-[8px] px-2 py-0.5 text-sm text-ink-faint transition-colors hover:bg-hover hover:text-ink disabled:pointer-events-none disabled:opacity-40"
          >
            ✕
          </button>
        )}
      </div>
      <Field label={t("settings.spriteMotifLabel")} help={t("settings.spriteMotifHelp")}>
        <Input
          value={motif}
          onChange={(e) => {
            setMotif(e.target.value);
            setSpriteDetail("");
          }}
          placeholder={t("settings.spriteMotifPlaceholder")}
          disabled={busy !== ""}
        />
      </Field>
      {preview && (
        <div className="flex items-center gap-4">
          <div className="h-24 w-24 overflow-hidden rounded-xl border border-hairline bg-white">
            <img
              src={agentApi.previewAvatarUrl(preview.path)}
              alt={t("settings.spritePreviewAlt")}
              className="h-full w-full object-cover"
              style={{ imageRendering: "pixelated" }}
            />
          </div>
          <div className="space-y-2">
            {preview.motif && (
              <div className="text-[12px] text-ink-faint">{t("create.hatchMotif", { motif: preview.motif })}</div>
            )}
            <div className="flex flex-wrap gap-2">
              <Button variant="primary" onClick={handleApply} disabled={disabled || remote || busy !== ""}>
                {busy === "apply" ? t("settings.spriteApplying") : t("settings.spriteApply")}
              </Button>
              <Button onClick={handleDiscard} disabled={busy !== ""}>
                {t("settings.spriteDiscard")}
              </Button>
            </div>
          </div>
        </div>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button onClick={handleGenerate} disabled={blocked} className="flex items-center gap-1.5">
          {busy === "generate" ? (
            <><span className="animate-spin">↻</span> {t("settings.spriteGenerating")}</>
          ) : preview ? (
            <>👾 {t("settings.spriteRegenerate")}</>
          ) : (
            <>👾 {t("settings.spriteGenerate")}</>
          )}
        </Button>
        {remote && <span className="text-[12px] text-ink-faint">{t("settings.spriteRemote")}</span>}
      </div>
    </div>
  );
}
