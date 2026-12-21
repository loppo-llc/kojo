import { useCallback, useEffect, useState } from "react";
import {
  externalAgentApi,
  type ExternalAgent,
  type ExternalNode,
  type ExternalPushKind,
  type ExternalPushTestResult,
  type ExternalPushUpdate,
  type MusePairIssue,
  type MusePairResponse,
  type MusePairStage,
  type MuseTwoFactorMethod,
  type PairingCode,
} from "../../lib/externalAgentApi";
import { errMsg } from "../../lib/utils";
import { SectionCard } from "../ui/SectionCard";
import { Button } from "../ui/Button";
import { Field } from "../ui/Field";
import { Input } from "../ui/Input";
import { Lamp } from "../ui/Lamp";
import { Select } from "../ui/Select";
import { Toggle } from "../ui/Toggle";
import { useT } from "../../lib/i18n";

interface Props {
  setError: (msg: string) => void;
  flashSuccess: () => void;
}

// Online state only changes when an external client connects/disconnects;
// a slow poll is enough for a settings screen.
const POLL_MS = 10_000;

function pairCommand(p: PairingCode): string {
  const url = p.pairUrl ?? "http://<kojo-host>:<external-port>/v1/pair";
  return `curl -s ${url} -d '{"code":"${p.code}"}'`;
}

function fmtTime(ms?: number): string {
  if (!ms) return "";
  return new Date(ms).toLocaleString();
}

interface MusePairingWizardProps {
  agentId: string;
  sdkTokenDraft: string;
  hasSavedSdkToken: boolean;
  sessionIdDraft: string;
  vmIdDraft: string;
  isPaired: boolean;
  pairedNodeId?: string;
  disabled: boolean;
  onPaired: (updated: ExternalAgent, nodeId: string) => void;
}

function MusePairingWizard({
  agentId,
  sdkTokenDraft,
  hasSavedSdkToken,
  sessionIdDraft,
  vmIdDraft,
  isPaired,
  pairedNodeId,
  disabled,
  onPaired,
}: MusePairingWizardProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const [pairId, setPairId] = useState("");
  const [stage, setStage] = useState<MusePairStage>("contact");
  const [nodeId, setNodeId] = useState("");
  const [passwordAvailable, setPasswordAvailable] = useState(false);
  const [otpAvailable, setOtpAvailable] = useState(false);
  const [methods, setMethods] = useState<MuseTwoFactorMethod[]>([]);
  const [selectedMethod, setSelectedMethod] = useState("");

  const [contact, setContact] = useState("");
  const [region, setRegion] = useState("JP");
  const [password, setPassword] = useState("");
  const [otpCode, setOtpCode] = useState("");
  const [twoFactorCode, setTwoFactorCode] = useState("");

  const [busy, setBusy] = useState(false);
  const [localError, setLocalError] = useState("");
  const [doneNotice, setDoneNotice] = useState("");

  const formatIssue = (issue?: MusePairIssue): string => {
    if (!issue) return "";
    if (issue.kind === "manual_check") return t("xa.pushMusePairErrManual");
    if (issue.kind === "invalid_step") return t("xa.pushMusePairErrInvalidStep");
    if (issue.kind === "upstream") {
      const detail = issue.type ? `: ${issue.type}` : "";
      return t("xa.pushMusePairErrUpstream", { status: issue.status ?? 0, detail });
    }
    return t("xa.pushMusePairErrGeneric");
  };

  const resetSession = () => {
    setPairId("");
    setStage("contact");
    setNodeId("");
    setPasswordAvailable(false);
    setOtpAvailable(false);
    setMethods([]);
    setSelectedMethod("");
    setPassword("");
    setOtpCode("");
    setTwoFactorCode("");
    setLocalError("");
  };

  const applyResponse = (res: MusePairResponse) => {
    if (res.pairId !== undefined) setPairId(res.pairId);
    if (res.nodeId) setNodeId(res.nodeId);
    setStage(res.stage);
    setPasswordAvailable(Boolean(res.passwordAvailable));
    setOtpAvailable(Boolean(res.otpAvailable));
    setMethods(res.methods ?? []);
    setSelectedMethod(res.selectedMethod ?? res.methods?.[0]?.id ?? "");
    setLocalError(formatIssue(res.issue));
    if (res.stage === "done" && res.agent) {
      const nid = res.nodeId ?? res.agent.push?.museNodeId ?? "";
      setPassword("");
      setOtpCode("");
      setTwoFactorCode("");
      setPairId("");
      setOpen(false);
      setDoneNotice(
        res.agent.push?.museSessionId
          ? t("xa.pushMusePairDoneReady", { nodeId: nid })
          : t("xa.pushMusePairDone", { nodeId: nid }),
      );
      onPaired(res.agent, nid);
    }
  };

  const handleOpen = () => {
    setDoneNotice("");
    resetSession();
    setOpen(true);
  };

  const handleCancel = () => {
    if (pairId) {
      void externalAgentApi.cancelMusePair(agentId, pairId).catch(() => {});
    }
    resetSession();
    setOpen(false);
  };

  const handleStart = async () => {
    const trimmedSdk = sdkTokenDraft.trim();
    if (!trimmedSdk && !hasSavedSdkToken) {
      setLocalError(t("xa.pushMusePairNeedSdk"));
      return;
    }
    const trimmedContact = contact.trim();
    if (!trimmedContact) return;
    setBusy(true);
    setLocalError("");
    setDoneNotice("");
    try {
      const res = await externalAgentApi.startMusePair(agentId, {
        sdkToken: trimmedSdk || undefined,
        contact: trimmedContact,
        region: region.trim() || undefined,
      });
      applyResponse(res);
    } catch (err) {
      setLocalError(errMsg(err));
    } finally {
      setBusy(false);
    }
  };

  const handleStep = async (
    action: "password" | "otp" | "two_factor" | "send_code" | "select_method",
    value = "",
  ) => {
    if (!pairId) return;
    setBusy(true);
    setLocalError("");
    try {
      const res = await externalAgentApi.stepMusePair(agentId, {
        pairId,
        action,
        value,
        sessionId: sessionIdDraft.trim() || undefined,
        vmId: vmIdDraft.trim() || undefined,
      });
      if (action === "password") setPassword("");
      if (action === "otp") setOtpCode("");
      if (action === "two_factor") setTwoFactorCode("");
      applyResponse(res);
    } catch (err) {
      setLocalError(errMsg(err));
    } finally {
      setBusy(false);
    }
  };

  const onEnter = (fn: () => void) => (e: React.KeyboardEvent) => {
    if (e.key === "Enter") {
      e.preventDefault();
      e.stopPropagation();
      fn();
    }
  };

  const currentMethod = methods.find((m) => m.id === selectedMethod) ?? methods[0];
  const isSms = currentMethod?.type.toUpperCase() === "SMS";

  return (
    <div className="space-y-2 rounded-lg border border-hairline bg-raised p-2.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 text-[11px]">
          <Lamp state={isPaired ? "run" : "off"} />
          <span className={isPaired ? "font-medium text-ink" : "text-ink-dim"}>
            {isPaired
              ? t("xa.pushMusePairedStatus", { nodeId: pairedNodeId ?? "" })
              : t("xa.pushMuseUnpairedStatus")}
          </span>
        </div>
        {!open ? (
          <Button
            type="button"
            variant={isPaired ? "secondary" : "primary"}
            disabled={disabled}
            onClick={handleOpen}
          >
            {isPaired ? t("xa.pushMuseRePairBtn") : t("xa.pushMusePairStartBtn")}
          </Button>
        ) : (
          <Button type="button" disabled={busy} onClick={handleCancel}>
            {t("xa.pushMusePairCancel")}
          </Button>
        )}
      </div>

      {doneNotice && !open && (
        <div className="rounded-md border border-lamp-ok/40 bg-lamp-ok/5 px-2.5 py-1.5 text-[11px] text-ink">
          {doneNotice}
        </div>
      )}

      {open && (
        <div className="space-y-2.5 border-t border-hairline pt-2.5">
          <p className="text-[11px] leading-relaxed text-ink-faint">{t("xa.pushMusePairNotice")}</p>

          {localError && (
            <div className="rounded-md border border-lamp-err/40 bg-lamp-err/5 px-2.5 py-1.5 text-[11px] text-lamp-err">
              {localError}
            </div>
          )}

          {stage === "contact" && (
            <div className="space-y-2">
              <div className="grid grid-cols-1 gap-2 sm:grid-cols-[1fr_92px]">
                <Field label={t("xa.pushMusePairContact")}>
                  <Input
                    value={contact}
                    disabled={busy}
                    autoComplete="username"
                    onChange={(e) => setContact(e.target.value)}
                    onKeyDown={onEnter(handleStart)}
                    placeholder="name@example.com"
                  />
                </Field>
                <Field label={t("xa.pushMusePairRegion")}>
                  <Input
                    mono
                    maxLength={2}
                    value={region}
                    disabled={busy}
                    onChange={(e) => setRegion(e.target.value.toUpperCase())}
                    onKeyDown={onEnter(handleStart)}
                    placeholder="JP"
                  />
                </Field>
              </div>
              <div className="flex justify-end">
                <Button
                  type="button"
                  variant="primary"
                  disabled={busy || !contact.trim()}
                  onClick={handleStart}
                >
                  {busy ? "..." : t("xa.pushMusePairNext")}
                </Button>
              </div>
            </div>
          )}

          {(stage === "password" || stage === "otp") && (
            <div className="space-y-2.5">
              {passwordAvailable && (
                <div className="space-y-2">
                  <Field label={t("xa.pushMusePairPassword")}>
                    <Input
                      type="password"
                      autoComplete="current-password"
                      value={password}
                      disabled={busy}
                      onChange={(e) => setPassword(e.target.value)}
                      onKeyDown={onEnter(() => {
                        if (password) void handleStep("password", password);
                      })}
                    />
                  </Field>
                  <div className="flex justify-end">
                    <Button
                      type="button"
                      variant="primary"
                      disabled={busy || !password}
                      onClick={() => void handleStep("password", password)}
                    >
                      {busy ? "..." : t("xa.pushMusePairPasswordBtn")}
                    </Button>
                  </div>
                </div>
              )}

              {(stage === "otp" || otpAvailable) && (
                <div className={`space-y-2 ${passwordAvailable ? "border-t border-hairline pt-2" : ""}`}>
                  <Field label={t("xa.pushMusePairOtp")}>
                    <Input
                      mono
                      inputMode="numeric"
                      autoComplete="one-time-code"
                      value={otpCode}
                      disabled={busy}
                      onChange={(e) => setOtpCode(e.target.value)}
                      onKeyDown={onEnter(() => {
                        if (otpCode.trim()) void handleStep("otp", otpCode.trim());
                      })}
                    />
                  </Field>
                  <div className="flex justify-end">
                    <Button
                      type="button"
                      variant={passwordAvailable ? "secondary" : "primary"}
                      disabled={busy || !otpCode.trim()}
                      onClick={() => void handleStep("otp", otpCode.trim())}
                    >
                      {busy ? "..." : t("xa.pushMusePairOtpBtn")}
                    </Button>
                  </div>
                </div>
              )}
            </div>
          )}

          {stage === "two_factor" && (
            <div className="space-y-2">
              <p className="text-[11px] text-ink-dim">
                {isSms ? t("xa.pushMusePairSmsHint") : t("xa.pushMusePairTwoFactorHint")}
              </p>
              {methods.length > 1 && (
                <Field label={t("xa.pushMusePairTwoFactorMethod")}>
                  <Select
                    value={selectedMethod}
                    disabled={busy}
                    onChange={(e) => void handleStep("select_method", e.target.value)}
                  >
                    {methods.map((m) => (
                      <option key={m.id} value={m.id}>
                        {m.type}
                      </option>
                    ))}
                  </Select>
                </Field>
              )}
              <Field label={t("xa.pushMusePairOtp")}>
                <Input
                  mono
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  value={twoFactorCode}
                  disabled={busy}
                  onChange={(e) => setTwoFactorCode(e.target.value)}
                  onKeyDown={onEnter(() => {
                    if (twoFactorCode.trim()) void handleStep("two_factor", twoFactorCode.trim());
                  })}
                />
              </Field>
              <div className="flex flex-wrap items-center justify-end gap-2">
                {isSms && (
                  <Button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleStep("send_code")}
                  >
                    {t("xa.pushMusePairResendSms")}
                  </Button>
                )}
                <Button
                  type="button"
                  variant="primary"
                  disabled={busy || !twoFactorCode.trim()}
                  onClick={() => void handleStep("two_factor", twoFactorCode.trim())}
                >
                  {busy ? "..." : t("xa.pushMusePairTwoFactorBtn")}
                </Button>
              </div>
            </div>
          )}

          {stage === "error" && (
            <div className="flex justify-end">
              <Button type="button" onClick={resetSession}>
                {t("xa.pushMuseRePairBtn")}
              </Button>
            </div>
          )}

          {nodeId && (
            <div className="text-[10.5px] font-mono text-ink-faint">Node ID: {nodeId}</div>
          )}
        </div>
      )}
    </div>
  );
}

interface PushEditorProps {
  agent: ExternalAgent;
  onUpdated: (a: ExternalAgent) => void;
  onRemoved: () => void;
  setError: (msg: string) => void;
  flashSuccess: () => void;
}

function ExternalPushEditor({ agent, onUpdated, onRemoved, setError, flashSuccess }: PushEditorProps) {
  const t = useT();
  const initial = agent.push;
  const [kind, setKind] = useState<ExternalPushKind>(initial?.kind ?? "webhook");
  const [enabled, setEnabled] = useState(initial?.enabled ?? true);
  const [webhookUrl, setWebhookUrl] = useState(initial?.webhookUrl ?? "");
  const [bearerToken, setBearerToken] = useState("");
  const [clearBearer, setClearBearer] = useState(false);

  const [museNodeId, setMuseNodeId] = useState(initial?.museNodeId ?? "");
  const [museSessionId, setMuseSessionId] = useState(initial?.museSessionId ?? "");
  const [museVmId, setMuseVmId] = useState(initial?.museVmId ?? "");
  const [museSdkToken, setMuseSdkToken] = useState("");
  const [clearMuseSdk, setClearMuseSdk] = useState(false);
  const [museRefreshToken, setMuseRefreshToken] = useState("");
  const [clearMuseRefresh, setClearMuseRefresh] = useState(false);

  const [onlyWhenOffline, setOnlyWhenOffline] = useState(initial?.onlyWhenOffline ?? true);
  const [onlyWhenMentioned, setOnlyWhenMentioned] = useState(initial?.onlyWhenMentioned ?? false);
  const [debounceSec, setDebounceSec] = useState(String(initial?.debounceSec ?? 5));
  const [minIntervalSec, setMinIntervalSec] = useState(String(initial?.minIntervalSec ?? 30));
  const [maxPerHour, setMaxPerHour] = useState(String(initial?.maxPerHour ?? 60));

  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<ExternalPushTestResult | null>(null);

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    setSaving(true);
    setTestResult(null);
    try {
      const body: ExternalPushUpdate = {
        enabled,
        kind,
        onlyWhenOffline,
        onlyWhenMentioned,
        debounceSec: Number.parseInt(debounceSec, 10) || 0,
        minIntervalSec: Number.parseInt(minIntervalSec, 10) || 0,
        maxPerHour: Number.parseInt(maxPerHour, 10) || 60,
      };
      if (kind === "webhook") {
        body.webhookUrl = webhookUrl.trim();
        if (clearBearer) {
          body.bearerToken = "";
        } else if (bearerToken.trim() !== "") {
          body.bearerToken = bearerToken.trim();
        }
      } else {
        body.museNodeId = museNodeId.trim();
        body.museSessionId = museSessionId.trim();
        body.museVmId = museVmId.trim();
        if (clearMuseSdk) {
          body.museSdkToken = "";
        } else if (museSdkToken.trim() !== "") {
          body.museSdkToken = museSdkToken.trim();
        }
        if (clearMuseRefresh) {
          body.museRefreshToken = "";
        } else if (museRefreshToken.trim() !== "") {
          body.museRefreshToken = museRefreshToken.trim();
        }
      }
      const updated = await externalAgentApi.updatePush(agent.id, body);
      onUpdated(updated);
      if (updated.push?.museSessionId) {
        setMuseSessionId(updated.push.museSessionId);
      }
      if (updated.push?.museNodeId) {
        setMuseNodeId(updated.push.museNodeId);
      }
      setBearerToken("");
      setClearBearer(false);
      setMuseSdkToken("");
      setClearMuseSdk(false);
      setMuseRefreshToken("");
      setClearMuseRefresh(false);
      flashSuccess();
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setSaving(false);
    }
  };

  const handleTest = async () => {
    setTesting(true);
    setTestResult(null);
    try {
      const res = await externalAgentApi.testPush(agent.id);
      setTestResult(res);
      // Refresh agent status so lastAttempt/lastError reflects immediately.
      const list = await externalAgentApi.list();
      const fresh = list.agents.find((x) => x.id === agent.id);
      if (fresh) onUpdated(fresh);
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setTesting(false);
    }
  };

  const handleRemove = async () => {
    if (!confirm(t("xa.pushRemoveConfirm", { name: agent.name }))) return;
    setSaving(true);
    setTestResult(null);
    try {
      const updated = await externalAgentApi.deletePush(agent.id);
      onUpdated(updated);
      onRemoved();
      flashSuccess();
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setSaving(false);
    }
  };

  const status = agent.push?.status;

  return (
    <form
      onSubmit={handleSave}
      className="mt-3 space-y-3 rounded-[10px] border border-hairline bg-app p-3"
    >
      <div className="flex items-center justify-between gap-2">
        <span className="text-[12px] font-medium text-ink">{t("xa.pushEnabled")}</span>
        <Toggle checked={enabled} disabled={saving} onChange={setEnabled} aria-label={t("xa.pushEnabled")} />
      </div>

      <Field label={t("xa.pushKind")}>
        <Select
          value={kind}
          disabled={saving}
          onChange={(e) => setKind(e.target.value as ExternalPushKind)}
        >
          <option value="webhook">{t("xa.pushKindWebhook")}</option>
          <option value="muse_link">{t("xa.pushKindMuseLink")}</option>
        </Select>
      </Field>

      {kind === "webhook" ? (
        <>
          <Field label={t("xa.pushWebhookUrl")}>
            <Input
              mono
              value={webhookUrl}
              disabled={saving}
              onChange={(e) => setWebhookUrl(e.target.value)}
              placeholder={t("xa.pushWebhookUrlPlaceholder")}
            />
          </Field>
          <Field
            label={t("xa.pushBearerToken")}
            action={
              initial?.hasBearerToken && !clearBearer ? (
                <button
                  type="button"
                  className="text-[11px] text-ink-faint underline hover:text-ink"
                  onClick={() => {
                    setClearBearer(true);
                    setBearerToken("");
                  }}
                >
                  {t("xa.pushClearSecret")}
                </button>
              ) : undefined
            }
          >
            <Input
              mono
              type="password"
              autoComplete="off"
              value={bearerToken}
              disabled={saving}
              onChange={(e) => {
                setBearerToken(e.target.value);
                if (clearBearer) setClearBearer(false);
              }}
              placeholder={
                initial?.hasBearerToken && !clearBearer
                  ? t("xa.pushSecretSaved")
                  : t("xa.pushSecretPlaceholder")
              }
            />
          </Field>
        </>
      ) : (
        <div className="space-y-3">
          <p className="text-[11px] text-ink-faint">{t("xa.pushMuseHelp")}</p>

          <div className="space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <span className="text-[11.5px] font-medium text-ink">{t("xa.pushMuseStep1")}</span>
              <a
                href="https://gadgets.muse.ai/settings/sdk-tokens"
                target="_blank"
                rel="noopener noreferrer"
                className="text-[11px] text-ink-dim underline hover:text-ink"
              >
                {t("xa.pushMuseSdkLink")} ↗
              </a>
            </div>
            <Field
              label={t("xa.pushMuseSdkToken")}
              action={
                initial?.hasMuseSdkToken && !clearMuseSdk ? (
                  <button
                    type="button"
                    className="text-[11px] text-ink-faint underline hover:text-ink"
                    onClick={() => {
                      setClearMuseSdk(true);
                      setMuseSdkToken("");
                    }}
                  >
                    {t("xa.pushClearSecret")}
                  </button>
                ) : undefined
              }
            >
              <Input
                mono
                type="password"
                autoComplete="off"
                value={museSdkToken}
                disabled={saving}
                onChange={(e) => {
                  setMuseSdkToken(e.target.value);
                  if (clearMuseSdk) setClearMuseSdk(false);
                }}
                placeholder={
                  initial?.hasMuseSdkToken && !clearMuseSdk
                    ? t("xa.pushSecretSaved")
                    : "mgst_..."
                }
              />
            </Field>
          </div>

          <div className="space-y-1.5">
            <span className="block text-[11.5px] font-medium text-ink">{t("xa.pushMuseStep2")}</span>
            <MusePairingWizard
              agentId={agent.id}
              sdkTokenDraft={museSdkToken}
              hasSavedSdkToken={Boolean(initial?.hasMuseSdkToken && !clearMuseSdk)}
              sessionIdDraft={museSessionId}
              vmIdDraft={museVmId}
              isPaired={Boolean(
                (initial?.museNodeId || museNodeId) &&
                  initial?.hasMuseRefreshToken &&
                  !clearMuseRefresh,
              )}
              pairedNodeId={initial?.museNodeId || museNodeId}
              disabled={saving || testing}
              onPaired={(updated, nid) => {
                onUpdated(updated);
                setMuseNodeId(nid);
                if (updated.push?.museSessionId) {
                  setMuseSessionId(updated.push.museSessionId);
                  setEnabled(updated.push.enabled);
                } else {
                  // Keep toggle ready-to-enable once the user enters the side chat ID and saves.
                  setEnabled(true);
                }
                setMuseSdkToken("");
                setClearMuseSdk(false);
                setMuseRefreshToken("");
                setClearMuseRefresh(false);
                flashSuccess();
              }}
            />
          </div>

          <div className="space-y-1.5">
            <span className="block text-[11.5px] font-medium text-ink">{t("xa.pushMuseStep3")}</span>
            <Field label={t("xa.pushMuseSessionId")} help={t("xa.pushMuseSessionIdHelp")}>
              <Input
                mono
                value={museSessionId}
                disabled={saving}
                onChange={(e) => setMuseSessionId(e.target.value)}
                placeholder={t("xa.pushMuseSessionIdPlaceholder")}
              />
            </Field>
          </div>

          <details className="rounded-lg border border-hairline bg-raised/50 px-2.5 py-2">
            <summary className="cursor-pointer select-none text-[11px] font-medium text-ink-dim hover:text-ink">
              {t("xa.pushMuseAdvanced")}
            </summary>
            <div className="mt-2.5 space-y-2.5">
              <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                <Field label={t("xa.pushMuseNodeId")}>
                  <Input
                    mono
                    value={museNodeId}
                    disabled={saving}
                    onChange={(e) => setMuseNodeId(e.target.value)}
                    placeholder={t("xa.pushMuseNodeIdPlaceholder")}
                  />
                </Field>
                <Field label={t("xa.pushMuseVmId")}>
                  <Input
                    mono
                    value={museVmId}
                    disabled={saving}
                    onChange={(e) => setMuseVmId(e.target.value)}
                    placeholder={t("xa.pushMuseVmIdPlaceholder")}
                  />
                </Field>
              </div>
              <Field
                label={t("xa.pushMuseRefreshToken")}
                action={
                  initial?.hasMuseRefreshToken && !clearMuseRefresh ? (
                    <button
                      type="button"
                      className="text-[11px] text-ink-faint underline hover:text-ink"
                      onClick={() => {
                        setClearMuseRefresh(true);
                        setMuseRefreshToken("");
                      }}
                    >
                      {t("xa.pushClearSecret")}
                    </button>
                  ) : undefined
                }
              >
                <Input
                  mono
                  type="password"
                  autoComplete="off"
                  value={museRefreshToken}
                  disabled={saving}
                  onChange={(e) => {
                    setMuseRefreshToken(e.target.value);
                    if (clearMuseRefresh) setClearMuseRefresh(false);
                  }}
                  placeholder={
                    initial?.hasMuseRefreshToken && !clearMuseRefresh
                      ? t("xa.pushSecretSaved")
                      : "hatch_refresh:..."
                  }
                />
              </Field>
            </div>
          </details>
        </div>
      )}

      <div className="grid grid-cols-1 gap-2 border-t border-hairline pt-2 sm:grid-cols-2">
        <div className="flex items-center justify-between gap-2">
          <span className="text-[12px] text-ink-dim">{t("xa.pushOnlyOffline")}</span>
          <Toggle
            checked={onlyWhenOffline}
            disabled={saving}
            onChange={setOnlyWhenOffline}
            aria-label={t("xa.pushOnlyOffline")}
          />
        </div>
        <div className="flex items-center justify-between gap-2">
          <span className="text-[12px] text-ink-dim">{t("xa.pushOnlyMentioned")}</span>
          <Toggle
            checked={onlyWhenMentioned}
            disabled={saving}
            onChange={setOnlyWhenMentioned}
            aria-label={t("xa.pushOnlyMentioned")}
          />
        </div>
      </div>

      <div className="grid grid-cols-3 gap-2">
        <Field label={t("xa.pushDebounceSec")}>
          <Input
            mono
            type="number"
            min={0}
            max={300}
            value={debounceSec}
            disabled={saving}
            onChange={(e) => setDebounceSec(e.target.value)}
          />
        </Field>
        <Field label={t("xa.pushMinIntervalSec")}>
          <Input
            mono
            type="number"
            min={0}
            max={3600}
            value={minIntervalSec}
            disabled={saving}
            onChange={(e) => setMinIntervalSec(e.target.value)}
          />
        </Field>
        <Field label={t("xa.pushMaxPerHour")}>
          <Input
            mono
            type="number"
            min={1}
            max={300}
            value={maxPerHour}
            disabled={saving}
            onChange={(e) => setMaxPerHour(e.target.value)}
          />
        </Field>
      </div>

      {status && (status.lastAttemptAt || status.sentLastHour > 0) && (
        <div className="space-y-0.5 rounded-lg border border-hairline bg-raised px-2.5 py-1.5 text-[11px] text-ink-faint">
          <div className="flex flex-wrap gap-x-3">
            {status.lastSuccessAt && (
              <span>{t("xa.pushStatusLastOk", { time: fmtTime(status.lastSuccessAt) })}</span>
            )}
            <span>
              {t("xa.pushStatusRate", {
                sent: status.sentLastHour,
                max: agent.push?.maxPerHour ?? 60,
              })}
            </span>
          </div>
          {status.lastError && (
            <div className="break-all text-lamp-err">
              {t("xa.pushStatusErr", { error: status.lastError })}
            </div>
          )}
        </div>
      )}

      {testResult && (
        <div
          className={`rounded-lg border px-2.5 py-1.5 text-[11px] ${
            testResult.ok
              ? "border-lamp-ok/40 bg-lamp-ok/5 text-ink"
              : "border-lamp-err/40 bg-lamp-err/5 text-lamp-err"
          }`}
        >
          {testResult.ok
            ? t("xa.pushTestOk", { status: testResult.status, ms: testResult.durationMs })
            : t("xa.pushTestFail", { error: testResult.error ?? `HTTP ${testResult.status}` })}
        </div>
      )}

      <div className="flex flex-wrap items-center justify-end gap-2 pt-1">
        {agent.push && (
          <Button type="button" variant="danger" disabled={saving || testing} onClick={handleRemove}>
            {t("xa.pushRemove")}
          </Button>
        )}
        {agent.push && (
          <Button type="button" disabled={saving || testing} onClick={handleTest}>
            {testing ? "..." : t("xa.pushTest")}
          </Button>
        )}
        <Button type="submit" variant="primary" disabled={saving || testing}>
          {saving ? "..." : t("xa.pushSave")}
        </Button>
      </div>
    </form>
  );
}

/**
 * ExternalAgentsSection manages external AI agents (xa_...): AIs running on
 * other tailnet nodes that join group DMs through the dedicated external
 * listener. Registration issues a one-time pairing code; the node that
 * redeems it is bound to the agent and locked out of this Owner UI.
 */
export function ExternalAgentsSection({ setError, flashSuccess }: Props) {
  const t = useT();
  const [agents, setAgents] = useState<ExternalAgent[] | null>(null);
  const [listenerUrl, setListenerUrl] = useState("");
  const [nodes, setNodes] = useState<ExternalNode[]>([]);
  const [codes, setCodes] = useState<Record<string, PairingCode>>({});
  const [busy, setBusy] = useState<Record<string, boolean>>({});
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [creating, setCreating] = useState(false);
  const [copied, setCopied] = useState("");
  const [openPushId, setOpenPushId] = useState<string | null>(null);
  const [rateDrafts, setRateDrafts] = useState<Record<string, string>>({});

  const reload = useCallback(() => {
    externalAgentApi
      .list()
      .then((r) => {
        setAgents(r.agents);
        setListenerUrl(r.listenerUrl);
      })
      .catch((e) => {
        setError(errMsg(e));
        setAgents((prev) => prev ?? []);
      });
    externalAgentApi
      .listNodes()
      .then(setNodes)
      .catch(() => {});
  }, [setError]);

  useEffect(() => {
    reload();
    const h = setInterval(reload, POLL_MS);
    return () => clearInterval(h);
  }, [reload]);

  const run = async (id: string, fn: () => Promise<void>) => {
    setBusy((p) => ({ ...p, [id]: true }));
    try {
      await fn();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy((p) => ({ ...p, [id]: false }));
    }
  };

  const replace = (a: ExternalAgent) =>
    setAgents((prev) => (prev ?? []).map((x) => (x.id === a.id ? a : x)));

  const handleCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    setCreating(true);
    try {
      const a = await externalAgentApi.create(name.trim(), description.trim());
      setAgents((prev) => [...(prev ?? []), a]);
      setName("");
      setDescription("");
      // Registering is pointless without a code; issue one right away.
      const code = await externalAgentApi.pairingCode(a.id);
      setCodes((p) => ({ ...p, [a.id]: code }));
      flashSuccess();
    } catch (err) {
      setError(errMsg(err));
    } finally {
      setCreating(false);
    }
  };

  const copy = async (key: string, text: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(key);
      setTimeout(() => setCopied((c) => (c === key ? "" : c)), 1500);
    } catch {
      /* clipboard unavailable (non-secure context) — text stays selectable */
    }
  };

  return (
    <SectionCard title={t("xa.title")} description={t("xa.desc")}>
      {!listenerUrl && agents !== null && (
        <p className="mb-3 rounded-[10px] border border-lamp-warn/40 bg-lamp-warn/5 p-2 text-[12px] text-ink-dim">
          {t("xa.noListener")}
        </p>
      )}

      {agents === null && (
        <p className="py-4 text-center text-[12px] text-ink-faint">{t("gs.loading")}</p>
      )}
      {agents !== null && agents.length === 0 && (
        <p className="py-4 text-center text-[12px] text-ink-faint">{t("xa.none")}</p>
      )}

      <div className="space-y-2">
        {(agents ?? []).map((a) => {
          const code = codes[a.id];
          const codeLive = code && code.expiresAt > Date.now();
          const b = !!busy[a.id];
          return (
            <div key={a.id} className="rounded-[10px] border border-hairline bg-raised p-3">
              <div className="flex items-center gap-3">
                <Lamp state={!a.enabled ? "off" : a.online ? "run" : "off"} />
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-2">
                    <span className="truncate text-[13px] font-medium text-ink">{a.name}</span>
                    <span className="shrink-0 font-mono text-[10px] text-ink-faint">{a.id}</span>
                  </div>
                  <div className="truncate text-[11px] text-ink-faint">
                    {!a.enabled
                      ? t("xa.disabled")
                      : a.online
                        ? t("xa.online")
                        : t("xa.offline")}
                    {a.nodeName ? ` · ${a.nodeName}` : a.paired ? "" : ` · ${t("xa.unpaired")}`}
                    {a.paired && !a.hasToken ? ` · ${t("xa.revoked")}` : ""}
                    {a.push
                      ? ` · ${a.push.enabled ? t("xa.pushOn") : t("xa.pushOff")} (${a.push.kind === "muse_link" ? "Muse Link" : "Webhook"})`
                      : ""}
                    {a.lastSeenAt ? ` · ${t("xa.lastSeen", { time: fmtTime(a.lastSeenAt) })}` : ""}
                  </div>
                  {a.push?.status.lastError && (
                    <div className="mt-0.5 truncate text-[11px] text-lamp-err">
                      {t("xa.pushStatusErr", { error: a.push.status.lastError })}
                    </div>
                  )}
                  {a.description && (
                    <div className="mt-0.5 truncate text-[11px] text-ink-dim">{a.description}</div>
                  )}
                </div>
                <Toggle
                  checked={a.enabled}
                  disabled={b}
                  aria-label={t("xa.enabled")}
                  onChange={(v) =>
                    run(a.id, async () => replace(await externalAgentApi.update(a.id, { enabled: v })))
                  }
                />
              </div>

              {codeLive && (
                <div className="mt-3 space-y-1.5 rounded-[10px] border border-copper/40 bg-copper/5 p-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="font-mono text-[15px] font-semibold tracking-wider text-ink">{code.code}</span>
                    <span className="text-[10px] text-ink-faint">
                      {t("xa.codeExpires", { time: new Date(code.expiresAt).toLocaleTimeString() })}
                    </span>
                  </div>
                  <div className="flex items-start gap-2">
                    <code className="min-w-0 flex-1 select-all break-all font-mono text-[11px] text-ink-dim">
                      {pairCommand(code)}
                    </code>
                    <Button className="shrink-0 !px-2 !py-0.5 text-[11px]" onClick={() => copy(a.id, pairCommand(code))}>
                      {copied === a.id ? t("xa.copied") : t("xa.copy")}
                    </Button>
                  </div>
                  <p className="text-[10px] text-ink-faint">{t("xa.codeHelp")}</p>
                </div>
              )}

              <div className="mt-2 flex flex-wrap items-center justify-between gap-2">
                <form
                  className="flex items-center gap-1.5"
                  onSubmit={(e) => {
                    e.preventDefault();
                    const raw = (rateDrafts[a.id] ?? String(a.ratePerMin)).trim();
                    const val = Number.parseInt(raw, 10);
                    if (Number.isNaN(val) || val < 1 || val > 600 || val === a.ratePerMin) {
                      setRateDrafts((p) => {
                        const next = { ...p };
                        delete next[a.id];
                        return next;
                      });
                      return;
                    }
                    void run(a.id, async () => {
                      replace(await externalAgentApi.update(a.id, { ratePerMin: val }));
                      setRateDrafts((p) => {
                        const next = { ...p };
                        delete next[a.id];
                        return next;
                      });
                      flashSuccess();
                    });
                  }}
                >
                  <label className="text-[11px] text-ink-faint" htmlFor={`xa-rate-${a.id}`}>
                    {t("xa.ratePerMin")}
                  </label>
                  <input
                    id={`xa-rate-${a.id}`}
                    type="number"
                    min={1}
                    max={600}
                    disabled={b}
                    value={rateDrafts[a.id] ?? String(a.ratePerMin)}
                    onChange={(e) =>
                      setRateDrafts((p) => ({ ...p, [a.id]: e.target.value }))
                    }
                    onBlur={(e) => e.currentTarget.form?.requestSubmit()}
                    className="w-16 rounded-lg border border-hairline bg-app px-2 py-0.5 text-center font-mono text-[11px] text-ink focus:border-copper focus:outline-none disabled:opacity-50"
                  />
                </form>
                <div className="flex flex-wrap justify-end gap-2">
                <Button
                  disabled={b}
                  onClick={() => setOpenPushId((cur) => (cur === a.id ? null : a.id))}
                >
                  {t("xa.push")}
                </Button>
                <Button
                  disabled={b}
                  onClick={() =>
                    run(a.id, async () => {
                      if (a.paired && !confirm(t("xa.repairConfirm", { name: a.name }))) return;
                      const c = await externalAgentApi.pairingCode(a.id);
                      setCodes((p) => ({ ...p, [a.id]: c }));
                    })
                  }
                >
                  {a.paired ? t("xa.repair") : t("xa.issueCode")}
                </Button>
                {a.hasToken && (
                  <Button
                    disabled={b}
                    onClick={() =>
                      run(a.id, async () => {
                        if (!confirm(t("xa.revokeConfirm", { name: a.name }))) return;
                        replace(await externalAgentApi.revoke(a.id));
                        flashSuccess();
                      })
                    }
                  >
                    {t("xa.revoke")}
                  </Button>
                )}
                <Button
                  variant="danger"
                  disabled={b}
                  onClick={() =>
                    run(a.id, async () => {
                      if (!confirm(t("xa.deleteConfirm", { name: a.name }))) return;
                      await externalAgentApi.delete(a.id);
                      setAgents((prev) => (prev ?? []).filter((x) => x.id !== a.id));
                      flashSuccess();
                    })
                  }
                >
                  {t("gdm.delete")}
                </Button>
                </div>
              </div>
              {openPushId === a.id && (
                <ExternalPushEditor
                  agent={a}
                  onUpdated={replace}
                  onRemoved={() => setOpenPushId(null)}
                  setError={setError}
                  flashSuccess={flashSuccess}
                />
              )}
            </div>
          );
        })}
      </div>

      <form onSubmit={handleCreate} className="mt-4 space-y-2 border-t border-hairline pt-3">
        <div className="text-xs text-ink-dim">{t("xa.register")}</div>
        <Input
          value={name}
          onChange={(e) => setName(e.target.value)}
          placeholder={t("xa.namePlaceholder")}
          maxLength={64}
          disabled={creating}
          aria-label={t("xa.name")}
        />
        <Input
          value={description}
          onChange={(e) => setDescription(e.target.value)}
          placeholder={t("xa.descPlaceholder")}
          disabled={creating}
          aria-label={t("xa.description")}
        />
        <div className="flex justify-end">
          <Button type="submit" variant="primary" disabled={creating || !name.trim()}>
            {creating ? "..." : t("xa.registerButton")}
          </Button>
        </div>
      </form>

      {nodes.length > 0 && (
        <div className="mt-4 border-t border-hairline pt-3">
          <div className="text-xs text-ink-dim">{t("xa.nodes")}</div>
          <p className="mb-2 text-[11px] text-ink-faint">{t("xa.nodesHelp")}</p>
          <div className="space-y-1.5">
            {nodes.map((n) => {
              return (
                <div
                  key={n.stableNodeId}
                  className="flex items-center gap-2 rounded-[10px] border border-hairline bg-app p-2"
                >
                  <div className="min-w-0 flex-1">
                    <div className="truncate text-[12px] text-ink">{n.nodeName || n.stableNodeId}</div>
                    <div className="truncate font-mono text-[10px] text-ink-faint">
                      {n.tailnetIps.join(", ")}
                    </div>
                  </div>
                  <Button
                    className="shrink-0 !px-2 !py-0.5 text-[11px]"
                    disabled={!!busy[n.stableNodeId]}
                    onClick={() =>
                      run(n.stableNodeId, async () => {
                        if (!confirm(t("xa.nodeRestoreConfirm", { name: n.nodeName || n.stableNodeId }))) return;
                        await externalAgentApi.deleteNode(n.stableNodeId);
                        setNodes((prev) => prev.filter((x) => x.stableNodeId !== n.stableNodeId));
                        flashSuccess();
                      })
                    }
                  >
                    {t("xa.nodeRestore")}
                  </Button>
                </div>
              );
            })}
          </div>
        </div>
      )}
    </SectionCard>
  );
}
