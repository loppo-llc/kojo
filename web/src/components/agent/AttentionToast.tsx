import { useEffect, useRef, useState } from "react";
import { agentApi, type AttentionState } from "../../lib/agentApi";
import { useT } from "../../lib/i18n";
import { RelTime } from "../ui/RelTime";

const POLL_MS = 5000;

// AttentionToast shows the page an agent raised (POST /attention) over its
// chat. Opening the chat does not clear the page: it stays here and on the
// dashboard row until the operator dismisses it, or the agent retracts it.
// Mount with key={agentId} so one agent's page never shows on another.
export function AttentionToast({ agentId }: { agentId: string }) {
  const t = useT();
  const [page, setPage] = useState<AttentionState | null>(null);
  const [dismissing, setDismissing] = useState(false);
  const [failed, setFailed] = useState(false);
  // Every request takes a number and only the latest one may commit, so a
  // poll that was in flight during a dismiss cannot bring the page back.
  const seqRef = useRef(0);
  const dismissingRef = useRef(false);

  useEffect(() => {
    const load = () => {
      if (document.visibilityState !== "visible" || dismissingRef.current) return;
      const seq = ++seqRef.current;
      agentApi
        .getAttention(agentId)
        .then((s) => {
          if (seq === seqRef.current) setPage(s.attention ? s : null);
        })
        .catch(() => {
          // Transient (or the holder is offline): keep what is shown.
        });
    };
    load();
    const interval = setInterval(load, POLL_MS);
    document.addEventListener("visibilitychange", load);
    return () => {
      seqRef.current++;
      clearInterval(interval);
      document.removeEventListener("visibilitychange", load);
    };
  }, [agentId]);

  const at = page?.at;
  useEffect(() => setFailed(false), [at]);

  if (!page || at === undefined) return null;

  const dismiss = async () => {
    dismissingRef.current = true;
    const seq = ++seqRef.current;
    setDismissing(true);
    setFailed(false);
    try {
      // Names the page on screen; a newer one survives and replaces it.
      const s = await agentApi.clearAttention(agentId, at);
      if (seq === seqRef.current) setPage(s.attention ? s : null);
    } catch {
      setFailed(true);
    } finally {
      dismissingRef.current = false;
      setDismissing(false);
    }
  };

  return (
    <div className="pointer-events-none absolute inset-x-0 top-full z-30 flex justify-center px-3 pt-2">
      <div
        role="status"
        className="pointer-events-auto flex w-full max-w-[480px] items-start gap-2 rounded-[10px] border border-copper/50 bg-raised px-3 py-2 shadow-xl shadow-black/40"
      >
        <span className="mt-1.5 h-2 w-2 shrink-0 animate-pulse rounded-full bg-copper" aria-hidden />
        <div className="min-w-0 flex-1">
          <div className="flex items-baseline gap-2">
            <span className="text-[13px] font-semibold text-copper">{t("dash.attention")}</span>
            <RelTime value={new Date(at).toISOString()} />
          </div>
          {page.reason && (
            <div className="mt-0.5 max-h-32 overflow-y-auto whitespace-pre-wrap break-words text-[13px] text-ink">
              {page.reason}
            </div>
          )}
          {failed && (
            <div className="mt-0.5 text-[12px] text-lamp-err">{t("chat.attentionDismissFailed")}</div>
          )}
        </div>
        <button
          type="button"
          onClick={() => void dismiss()}
          disabled={dismissing}
          className="-mr-1 flex h-8 w-8 shrink-0 items-center justify-center rounded-[10px] text-lg text-ink-dim transition-colors hover:bg-hover hover:text-ink disabled:opacity-40"
          title={t("common.dismiss")}
          aria-label={t("common.dismiss")}
        >
          <span aria-hidden>×</span>
        </button>
      </div>
    </div>
  );
}
