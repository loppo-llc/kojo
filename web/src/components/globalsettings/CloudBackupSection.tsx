import { useCallback, useEffect, useRef, useState } from "react";
import { api, type CloudBackupStatus, type CloudBackupUpdate } from "../../lib/api";
import { useT } from "../../lib/i18n";
import { errMsg } from "../../lib/utils";
import { Banner } from "../ui/Banner";
import { Button } from "../ui/Button";
import { Field } from "../ui/Field";
import { Input } from "../ui/Input";
import { SectionCard } from "../ui/SectionCard";
import { Select } from "../ui/Select";
import { Toggle } from "../ui/Toggle";

interface Props {
  setError: (msg: string) => void;
  flashSuccess: () => void;
}

const POLL_MS = 3000;

function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let val = bytes;
  let idx = 0;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return idx === 0 ? `${val} B` : `${val.toFixed(val >= 10 ? 1 : 2)} ${units[idx]}`;
}

function formatTimestamp(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString();
}

export function CloudBackupSection({ setError, flashSuccess }: Props) {
  const t = useT();
  const [status, setStatus] = useState<CloudBackupStatus | null>(null);
  const [unsupported, setUnsupported] = useState(false);

  // Form fields (kept separate from live status so background polling never clobbers edits).
  const [enabled, setEnabled] = useState(false);
  const [repo, setRepo] = useState("");
  const [s3Region, setS3Region] = useState("");
  const [dailyHourLocal, setDailyHourLocal] = useState(4);
  const [includeProviderTranscripts, setIncludeProviderTranscripts] = useState(true);
  const [keepDaily, setKeepDaily] = useState(14);
  const [keepWeekly, setKeepWeekly] = useState(8);
  const [keepMonthly, setKeepMonthly] = useState(12);
  const [s3AccessKeyId, setS3AccessKeyId] = useState("");
  const [s3SecretAccessKey, setS3SecretAccessKey] = useState("");
  const [resticPassword, setResticPassword] = useState("");

  const [saving, setSaving] = useState(false);
  const [starting, setStarting] = useState(false);
  const mountedRef = useRef(true);

  const syncFormFromStatus = useCallback((s: CloudBackupStatus) => {
    setEnabled(s.enabled);
    setRepo(s.repo);
    setS3Region(s.s3Region ?? "");
    setDailyHourLocal(s.dailyHourLocal);
    setIncludeProviderTranscripts(s.includeProviderTranscripts);
    setKeepDaily(s.keepDaily);
    setKeepWeekly(s.keepWeekly);
    setKeepMonthly(s.keepMonthly);
  }, []);

  useEffect(() => {
    mountedRef.current = true;
    api.system.cloudBackup
      .get()
      .then((s) => {
        if (!mountedRef.current) return;
        setStatus(s);
        syncFormFromStatus(s);
      })
      .catch((err: unknown) => {
        if (!mountedRef.current) return;
        const msg = errMsg(err);
        if (msg.includes("501") || msg.toLowerCase().includes("not enabled")) {
          setUnsupported(true);
          return;
        }
        setError(msg);
      });
    return () => {
      mountedRef.current = false;
    };
  }, [setError, syncFormFromStatus]);

  useEffect(() => {
    if (!status?.running) return;
    const id = window.setInterval(() => {
      api.system.cloudBackup
        .get()
        .then((fresh) => {
          if (!mountedRef.current) return;
          setStatus(fresh);
        })
        .catch(() => {
          // Ignore transient poll errors while backup is running.
        });
    }, POLL_MS);
    return () => window.clearInterval(id);
  }, [status?.running]);

  if (unsupported) {
    return null;
  }

  const handleSave = async () => {
    setError("");
    setSaving(true);
    try {
      const payload: CloudBackupUpdate = {
        enabled,
        repo: repo.trim(),
        s3Region: s3Region.trim(),
        dailyHourLocal,
        includeProviderTranscripts,
        keepDaily: Number.isFinite(keepDaily) ? keepDaily : 14,
        keepWeekly: Number.isFinite(keepWeekly) ? keepWeekly : 8,
        keepMonthly: Number.isFinite(keepMonthly) ? keepMonthly : 12,
      };
      if (s3AccessKeyId.trim() !== "") {
        payload.s3AccessKeyId = s3AccessKeyId.trim();
      }
      if (s3SecretAccessKey.trim() !== "") {
        payload.s3SecretAccessKey = s3SecretAccessKey.trim();
      }
      if (resticPassword !== "") {
        payload.resticPassword = resticPassword;
      }
      const updated = await api.system.cloudBackup.update(payload);
      if (!mountedRef.current) return;
      setStatus(updated);
      syncFormFromStatus(updated);
      setS3AccessKeyId("");
      setS3SecretAccessKey("");
      setResticPassword("");
      flashSuccess();
    } catch (e) {
      if (mountedRef.current) setError(errMsg(e));
    } finally {
      if (mountedRef.current) setSaving(false);
    }
  };

  const handleRunNow = async () => {
    setError("");
    setStarting(true);
    try {
      await api.system.cloudBackup.run();
      if (!mountedRef.current) return;
      setStatus((prev) => (prev ? { ...prev, running: true } : prev));
    } catch (e) {
      if (mountedRef.current) setError(errMsg(e));
    } finally {
      if (mountedRef.current) setStarting(false);
    }
  };

  const isRunning = Boolean(status?.running);
  const resticMissing = status !== null && !status.resticAvailable;

  return (
    <SectionCard title={t("gs.cloudBackup")} description={t("gs.cloudBackupDesc")}>
      {resticMissing && (
        <Banner tone="error" className="mb-4">
          {t("gs.cloudBackupResticMissing")}
        </Banner>
      )}

      <div className="space-y-4">
        <div className="flex items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="text-[13px] text-ink">{t("gs.cloudBackupEnable")}</div>
            <div className="mt-0.5 text-[12px] text-ink-faint">{t("gs.cloudBackupEnableHelp")}</div>
          </div>
          <Toggle
            checked={enabled}
            onChange={setEnabled}
            aria-label={t("gs.cloudBackupEnable")}
          />
        </div>

        <Field
          label={t("gs.cloudBackupRepo")}
          htmlFor="gs-cb-repo"
          help={t("gs.cloudBackupRepoHelp")}
        >
          <Input
            id="gs-cb-repo"
            mono
            value={repo}
            onChange={(e) => setRepo(e.target.value)}
            placeholder="s3:https://s3.example.com/bucket/kojo"
          />
        </Field>

        <Field
          label={t("gs.cloudBackupRegion")}
          htmlFor="gs-cb-region"
          help={t("gs.cloudBackupRegionHelp")}
        >
          <Input
            id="gs-cb-region"
            mono
            value={s3Region}
            onChange={(e) => setS3Region(e.target.value)}
            placeholder={t("gs.cloudBackupRegionPlaceholder")}
          />
        </Field>

        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <Field label={t("gs.cloudBackupHour")} htmlFor="gs-cb-hour">
            <Select
              id="gs-cb-hour"
              value={String(dailyHourLocal)}
              onChange={(e) => setDailyHourLocal(Number(e.target.value))}
            >
              {Array.from({ length: 24 }, (_, h) => (
                <option key={h} value={String(h)}>
                  {String(h).padStart(2, "0")}:15
                </option>
              ))}
            </Select>
          </Field>

          <Field label={t("gs.cloudBackupRetention")}>
            <div className="grid grid-cols-3 gap-2">
              <Input
                type="number"
                min={0}
                max={3650}
                value={keepDaily}
                onChange={(e) => setKeepDaily(Number(e.target.value))}
                aria-label={t("gs.cloudBackupKeepDaily")}
                title={t("gs.cloudBackupKeepDaily")}
              />
              <Input
                type="number"
                min={0}
                max={3650}
                value={keepWeekly}
                onChange={(e) => setKeepWeekly(Number(e.target.value))}
                aria-label={t("gs.cloudBackupKeepWeekly")}
                title={t("gs.cloudBackupKeepWeekly")}
              />
              <Input
                type="number"
                min={0}
                max={3650}
                value={keepMonthly}
                onChange={(e) => setKeepMonthly(Number(e.target.value))}
                aria-label={t("gs.cloudBackupKeepMonthly")}
                title={t("gs.cloudBackupKeepMonthly")}
              />
            </div>
          </Field>
        </div>

        <div className="flex items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="text-[13px] text-ink">{t("gs.cloudBackupIncludeTranscripts")}</div>
            <div className="mt-0.5 text-[12px] text-ink-faint">
              {t("gs.cloudBackupIncludeTranscriptsHelp")}
            </div>
          </div>
          <Toggle
            checked={includeProviderTranscripts}
            onChange={setIncludeProviderTranscripts}
            aria-label={t("gs.cloudBackupIncludeTranscripts")}
          />
        </div>

        <div className="space-y-3 rounded-lg border border-hairline bg-raised/40 p-3">
          <div className="text-[12px] font-medium text-ink-dim">{t("gs.cloudBackupSecrets")}</div>
          <Field label={t("gs.cloudBackupAccessKey")} htmlFor="gs-cb-ak">
            <Input
              id="gs-cb-ak"
              type="password"
              autoComplete="off"
              mono
              value={s3AccessKeyId}
              onChange={(e) => setS3AccessKeyId(e.target.value)}
              placeholder={
                status?.s3AccessKeyIdConfigured
                  ? t("gs.cloudBackupSecretConfigured")
                  : t("gs.cloudBackupSecretUnset")
              }
            />
          </Field>
          <Field label={t("gs.cloudBackupSecretKey")} htmlFor="gs-cb-sk">
            <Input
              id="gs-cb-sk"
              type="password"
              autoComplete="off"
              mono
              value={s3SecretAccessKey}
              onChange={(e) => setS3SecretAccessKey(e.target.value)}
              placeholder={
                status?.s3SecretAccessKeyConfigured
                  ? t("gs.cloudBackupSecretConfigured")
                  : t("gs.cloudBackupSecretUnset")
              }
            />
          </Field>
          <Field label={t("gs.cloudBackupPassword")} htmlFor="gs-cb-pw">
            <Input
              id="gs-cb-pw"
              type="password"
              autoComplete="off"
              mono
              value={resticPassword}
              onChange={(e) => setResticPassword(e.target.value)}
              placeholder={
                status?.resticPasswordConfigured
                  ? t("gs.cloudBackupSecretConfigured")
                  : t("gs.cloudBackupSecretUnset")
              }
            />
          </Field>
        </div>

        <div className="flex flex-wrap gap-2">
          <Button variant="primary" onClick={handleSave} disabled={saving}>
            {saving ? t("gs.cloudBackupSaving") : t("gs.cloudBackupSave")}
          </Button>
          <Button
            variant="secondary"
            onClick={handleRunNow}
            disabled={isRunning || starting || resticMissing}
          >
            {isRunning
              ? t("gs.cloudBackupRunning")
              : starting
                ? t("gs.cloudBackupStarting")
                : t("gs.cloudBackupRunNow")}
          </Button>
        </div>

        {status && (
          <div className="space-y-1.5 rounded-lg border border-hairline bg-raised p-3 text-[12px]">
            <div className="font-medium text-ink-dim">{t("gs.cloudBackupStatus")}</div>
            {isRunning && <div className="text-copper">{t("gs.cloudBackupRunning")}</div>}
            <div className="flex justify-between gap-2">
              <span className="text-ink-faint">{t("gs.cloudBackupLastSuccess")}</span>
              <span className="text-ink">
                {status.lastSuccessAt ? formatTimestamp(status.lastSuccessAt) : t("gs.cloudBackupNever")}
              </span>
            </div>
            {status.lastSnapshotId && (
              <div className="flex justify-between gap-2">
                <span className="text-ink-faint">{t("gs.cloudBackupSnapshotId")}</span>
                <span className="font-mono text-ink" title={status.lastSnapshotId}>
                  {status.lastSnapshotId.slice(0, 12)}
                </span>
              </div>
            )}
            {status.lastSuccessAt && (
              <div className="flex justify-between gap-2">
                <span className="text-ink-faint">{t("gs.cloudBackupBytesAdded")}</span>
                <span className="font-mono text-ink">{formatBytes(status.bytesAdded)}</span>
              </div>
            )}
            {status.enabled && status.nextRunAt && (
              <div className="flex justify-between gap-2">
                <span className="text-ink-faint">{t("gs.cloudBackupNextRun")}</span>
                <span className="text-ink">{formatTimestamp(status.nextRunAt)}</span>
              </div>
            )}
            {status.lastWarning && (
              <Banner tone="warn" className="mt-2">
                {status.lastWarning}
              </Banner>
            )}
            {status.lastError && (
              <Banner tone="error" className="mt-2">
                {status.lastError}
              </Banner>
            )}
          </div>
        )}
      </div>
    </SectionCard>
  );
}
