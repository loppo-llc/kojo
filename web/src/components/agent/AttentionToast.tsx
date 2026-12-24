import { useEffect, useRef, useState } from "react";
import { agentApi, type AttentionItem, type AttentionState } from "../../lib/agentApi";
import { useT } from "../../lib/i18n";
import { RelTime } from "../ui/RelTime";

const POLL_MS = 5000;

function normalizeItems(s: AttentionState): AttentionItem[] {
  if (s.items && s.items.length > 0) return s.items;
  if (s.attention && s.at !== undefined) {
    return [{ reason: s.reason, at: s.at }];
  }
  return [];
}

// AttentionToast shows stacked pages an agent raised (POST /attention) over
// its chat. Opening the chat does not clear them: they stay stacked here and
// on the dashboard row until the operator dismisses them individually or all
// at once, or the agent retracts them.
// Mount with key={agentId} so one agent's pages never show on another.
export function AttentionToast({ agentId }: { agentId: string }) {
  const t = useT();
  const [items, setItems] = useState<AttentionItem[]>([]);
  const [collapsed, setCollapsed] = useState(false);
  const [dismissingAts, setDismissingAts] = useState<Set<number>>(() => new Set());
  const [dismissingAll, setDismissingAll] = useState(false);
  const [failedAt, setFailedAt] = useState<number | "all" | null>(null);
  // Every request takes a number and only the latest one may commit, so a
  // poll that was in flight during a dismiss cannot bring a page back.
  const seqRef = useRef(0);
  const inFlightDismissRef = useRef(0);

  useEffect(() => {
    const load = () => {
      if (document.visibilityState !== "visible" || inFlightDismissRef.current > 0) return;
      const seq = ++seqRef.current;
      agentApi
        .getAttention(agentId)
        .then((s) => {
          if (seq === seqRef.current) setItems(normalizeItems(s));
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

  useEffect(() => {
    if (items.length <= 1) setCollapsed(false);
    if (typeof failedAt === "number" && !items.some((i) => i.at === failedAt)) {
      setFailedAt(null);
    } else if (failedAt === "all" && items.length === 0) {
      setFailedAt(null);
    }
  }, [items, failedAt]);

  if (items.length === 0) return null;

  const dismissOne = async (at: number) => {
    inFlightDismissRef.current++;
    const seq = ++seqRef.current;
    setDismissingAts((prev) => {
      const next = new Set(prev);
      next.add(at);
      return next;
    });
    setFailedAt((prev) => (prev === at ? null : prev));
    try {
      // Names the specific stacked page; other pages survive and come back.
      const s = await agentApi.clearAttention(agentId, at);
      if (seq === seqRef.current) setItems(normalizeItems(s));
    } catch {
      setFailedAt(at);
    } finally {
      inFlightDismissRef.current--;
      setDismissingAts((prev) => {
        if (!prev.has(at)) return prev;
        const next = new Set(prev);
        next.delete(at);
        return next;
      });
    }
  };

  const dismissAll = async () => {
    inFlightDismissRef.current++;
    const seq = ++seqRef.current;
    setDismissingAll(true);
    setFailedAt(null);
    try {
      const s = await agentApi.clearAttention(agentId);
      if (seq === seqRef.current) setItems(normalizeItems(s));
    } catch {
      setFailedAt("all");
    } finally {
      inFlightDismissRef.current--;
      setDismissingAll(false);
    }
  };

  const multi = items.length > 1;
  const visibleItems = multi && collapsed ? items.slice(0, 1) : items;
  const hiddenCount = items.length - visibleItems.length;

  return (
    <div className="pointer-events-none absolute inset-x-0 top-full z-30 flex justify-center px-3 pt-2">
      <div className="pointer-events-auto flex w-full max-w-[480px] flex-col gap-1.5">
        {multi && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-[10px] border border-copper/40 bg-raised/95 px-3 py-1.5 shadow-lg shadow-black/35 backdrop-blur-sm">
            <div className="flex items-center gap-1.5 text-[12px] font-semibold text-copper">
              <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-copper" aria-hidden />
              <span>{t("chat.attentionCount", { count: items.length })}</span>
            </div>
            <div className="flex items-center gap-1">
              <button
                type="button"
                onClick={() => setCollapsed((c) => !c)}
                aria-expanded={!collapsed}
                className="rounded-[8px] px-2 py-0.5 text-[12px] text-ink-dim transition-colors hover:bg-hover hover:text-ink"
              >
                {collapsed
                  ? t("chat.attentionShowMore", { count: hiddenCount })
                  : t("chat.attentionCollapse")}
              </button>
              <button
                type="button"
                onClick={() => void dismissAll()}
                disabled={dismissingAll || dismissingAts.size > 0}
                className="rounded-[8px] px-2 py-0.5 text-[12px] font-medium text-copper transition-colors hover:bg-copper/15 disabled:opacity-40"
              >
                {t("chat.attentionDismissAll")}
              </button>
            </div>
            {failedAt === "all" && (
              <div className="w-full text-[12px] text-lamp-err">{t("chat.attentionDismissFailed")}</div>
            )}
          </div>
        )}
        <div className="-mx-1 flex max-h-[45vh] flex-col gap-1.5 overflow-y-auto px-1 pb-1">
          {visibleItems.map((item, idx) => {
            const busy = dismissingAll || dismissingAts.has(item.at);
            return (
              <div
                key={item.at}
                role="status"
                className="flex w-full items-start gap-2 rounded-[10px] border border-copper/50 bg-raised px-3 py-2 shadow-xl shadow-black/40"
              >
                <span
                  className={`mt-1.5 h-2 w-2 shrink-0 rounded-full ${
                    idx === 0 ? "animate-pulse bg-copper" : "bg-copper/60"
                  }`}
                  aria-hidden
                />
                <div className="min-w-0 flex-1">
                  <div className="flex items-baseline gap-2">
                    <span className="text-[13px] font-semibold text-copper">{t("dash.attention")}</span>
                    <RelTime value={new Date(item.at).toISOString()} />
                  </div>
                  {item.reason && (
                    <div className="mt-0.5 max-h-32 overflow-y-auto whitespace-pre-wrap break-words text-[13px] text-ink">
                      {item.reason}
                    </div>
                  )}
                  {failedAt === item.at && (
                    <div className="mt-0.5 text-[12px] text-lamp-err">{t("chat.attentionDismissFailed")}</div>
                  )}
                </div>
                <button
                  type="button"
                  onClick={() => void dismissOne(item.at)}
                  disabled={busy}
                  className="-mr-1 flex h-8 w-8 shrink-0 items-center justify-center rounded-[10px] text-lg text-ink-dim transition-colors hover:bg-hover hover:text-ink disabled:opacity-40"
                  title={t("common.dismiss")}
                  aria-label={t("common.dismiss")}
                >
                  <span aria-hidden>×</span>
                </button>
              </div>
            );
          })}
        </div>
      </div>
    </div>
  );
}
