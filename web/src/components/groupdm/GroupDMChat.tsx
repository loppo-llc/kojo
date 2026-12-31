import { memo, useEffect, useRef, useState, useCallback } from "react";
import { useParams, useNavigate } from "react-router";
import {
  groupdmApi,
  USER_SENDER_ID,
  type GroupDMInfo,
  type GroupDMStyle,
  type GroupDMVenue,
  DEFAULT_GROUPDM_VENUE,
  DEFAULT_MAX_HOPS,
  MAX_MAX_HOPS,
  setLastRead,
  clearLastRead,
  type GroupActiveAgent,
  type GroupMessage,
} from "../../lib/groupdmApi";
import { useEnterSends } from "../../lib/preferences";
import { formatTime } from "../../lib/utils";
import { reuseUnchangedMessages } from "../../lib/reuseUnchanged";
import { useFileUpload } from "../../hooks/useFileUpload";
import { useComposerAttachInput } from "../../hooks/useComposerAttachInput";
import { useDraftInput } from "../../hooks/useDraftInput";
import { useAutoGrowTextarea } from "../../hooks/useAutoGrowTextarea";
import { useChatScroll } from "../../hooks/useChatScroll";
import { useChatPagination } from "../../hooks/useChatPagination";
import {
  DismissibleError,
  PendingAttachments,
  LoadMoreButton,
  AttachButton,
  DropOverlay,
  SendButton,
  enterToSend,
} from "../chatComposer";
import { AgentAvatar } from "../agent/AgentAvatar";
import { AttachmentList, MessageContent } from "../agent/ChatMessage";
import { useT } from "../../lib/i18n";
import { ExternalMembersMenu } from "./ExternalMembersMenu";
import { isExternalId } from "../../lib/externalAgentApi";
import { RestartSendConfirmDialog } from "../ui/RestartSendConfirmDialog";
import { isServerRestartingError } from "../../lib/restartError";

const PAGE_SIZE = 50;

export function GroupDMChat() {
  const t = useT();
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();

  const [group, setGroup] = useState<GroupDMInfo | null>(null);
  const [messages, setMessages] = useState<GroupMessage[]>([]);
  const [activeAgents, setActiveAgents] = useState<GroupActiveAgent[]>([]);
  const [hasMore, setHasMore] = useState(false);

  const { scrollContainerRef, suppressAutoScrollRef, scrollRestoreRef } =
    useChatScroll(messages, id);
  const fetchOlder = useCallback(
    (oldestId: string) => groupdmApi.messages(id!, PAGE_SIZE, oldestId),
    [id],
  );
  const { loadOlderMessages, loadingMoreRef } = useChatPagination<GroupMessage>({
    enabled: !!id,
    hasMore,
    messages,
    scrollContainerRef,
    suppressAutoScrollRef,
    scrollRestoreRef,
    fetchOlder,
    setMessages,
    setHasMore,
  });

  const [notFound, setNotFound] = useState(false);
  const [showStyleMenu, setShowStyleMenu] = useState(false);
  const [showVenueMenu, setShowVenueMenu] = useState(false);
  const [editingCooldown, setEditingCooldown] = useState(false);
  const [cooldownInput, setCooldownInput] = useState("");
  const [editingMaxHops, setEditingMaxHops] = useState(false);
  const [maxHopsInput, setMaxHopsInput] = useState("");
  const [editingName, setEditingName] = useState(false);
  const [nameInput, setNameInput] = useState("");
  const nameInputRef = useRef<HTMLInputElement>(null);

  const [showDeleteDialog, setShowDeleteDialog] = useState(false);
  const [deleteNotify, setDeleteNotify] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");
  const deleteDialogRef = useRef<HTMLDivElement>(null);

  const [showClearDialog, setShowClearDialog] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [clearError, setClearError] = useState("");
  const clearDialogRef = useRef<HTMLDivElement>(null);

  const { input, setInput, clearDraft } = useDraftInput("groupdm-draft", id);
  const [sending, setSending] = useState(false);
  const [sendError, setSendError] = useState<string | null>(null);
  const [restartConfirm, setRestartConfirm] = useState(false);
  const { textareaRef, resize: handleTextareaInput } = useAutoGrowTextarea(input);
  const [enterSends] = useEnterSends();
  const pollGenerationRef = useRef(0);
  const quickRefreshTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const {
    pendingFiles,
    setPendingFiles,
    uploading,
    uploadError,
    setUploadError,
    fileInputRef,
    handleFileSelect,
    addFiles,
    removePendingFile,
  } = useFileUpload(undefined, id);
  const attachInput = useComposerAttachInput({
    addFiles,
    disabled: sending,
    onError: setUploadError,
  });

  useEffect(() => {
    if (!id) return;
    setSendError(null);
    requestAnimationFrame(handleTextareaInput);
  }, [id, handleTextareaInput]);

  useEffect(() => {
    if (editingName) {
      nameInputRef.current?.focus();
      nameInputRef.current?.select();
    }
  }, [editingName]);

  useEffect(() => {
    if (showDeleteDialog) deleteDialogRef.current?.focus();
  }, [showDeleteDialog]);

  useEffect(() => {
    if (showClearDialog) clearDialogRef.current?.focus();
  }, [showClearDialog]);

  useEffect(() => {
    pollGenerationRef.current += 1;
    if (quickRefreshTimerRef.current) {
      clearTimeout(quickRefreshTimerRef.current);
      quickRefreshTimerRef.current = null;
    }
    setGroup(null);
    setMessages([]);
    setActiveAgents([]);
    setHasMore(false);
    setNotFound(false);
    setEditingName(false);
    setShowDeleteDialog(false);
    setDeleteNotify(false);
    setDeleteError("");
    setShowClearDialog(false);
    setClearing(false);
    setClearError("");
    setPendingFiles([]);
    setUploadError(null);
    return () => {
      if (quickRefreshTimerRef.current) {
        clearTimeout(quickRefreshTimerRef.current);
        quickRefreshTimerRef.current = null;
      }
    };
  }, [id, setPendingFiles, setUploadError]);

  useEffect(() => {
    if (!id) {
      setNotFound(true);
      return;
    }
    groupdmApi.get(id).then(setGroup).catch((e) => {
      if (e instanceof Error && e.message.startsWith("404")) {
        setNotFound(true);
      }
    });
  }, [id]);

  const initialLoadDone = useRef(false);
  const lastHeadRef = useRef<string>("");
  const lastMarkedReadRef = useRef<string>("");
  useEffect(() => {
    if (!id || notFound) return;
    initialLoadDone.current = false;
    lastHeadRef.current = "";
    lastMarkedReadRef.current = "";
    const load = () => {
      const generation = pollGenerationRef.current;
      groupdmApi
        .messages(id, PAGE_SIZE)
        .then((r) => {
          if (generation !== pollGenerationRef.current) return;
          const head = r.messages.length > 0 ? r.messages[r.messages.length - 1].id : "";
          if (head !== lastHeadRef.current) {
            groupdmApi
              .get(id)
              .then((g) => {
                if (generation !== pollGenerationRef.current) return;
                lastHeadRef.current = head;
                setGroup(g);
              })
              .catch(() => {});
          }
          if (head && head !== lastMarkedReadRef.current) {
            groupdmApi
              .markRead(id, head)
              .then(() => {
                lastMarkedReadRef.current = head;
              })
              .catch(() => {});
          }
          setActiveAgents(r.activeAgents ?? []);
          setMessages((prev) => {
            if (!r.hasMore) return reuseUnchangedMessages(prev, r.messages);
            const prevIndex = new Map(prev.map((m, i) => [m.id, i]));
            const overlap = r.messages.find((m) => prevIndex.has(m.id));
            const newIds = new Set(r.messages.map((m) => m.id));
            const older = overlap
              ? prev.slice(0, prevIndex.get(overlap.id))
              : prev.filter((m) => !newIds.has(m.id));
            return reuseUnchangedMessages(prev, [...older, ...r.messages]);
          });
          if (r.messages.length > 0) {
            setLastRead(id, r.messages[r.messages.length - 1].id);
          }
          if (!initialLoadDone.current) {
            setHasMore(r.hasMore);
            initialLoadDone.current = true;
          } else if (!r.hasMore) {
            setHasMore(false);
          }
        })
        .catch(console.error);
    };
    load();
    const interval = setInterval(load, 3000);
    return () => clearInterval(interval);
  }, [id, notFound]);

  const handleSend = useCallback(async (allowDuringRestart = false) => {
    const files = pendingFiles;
    const text = input.trim();
    if ((!text && files.length === 0) || sending || uploading || !id) return;
    setSending(true);
    setSendError(null);
    try {
      const sent = allowDuringRestart
        ? await groupdmApi.postUserMessage(
            id,
            text,
            files.length > 0 ? files : undefined,
            true,
          )
        : await groupdmApi.postUserMessage(
            id,
            text,
            files.length > 0 ? files : undefined,
          );
      clearDraft();
      setPendingFiles([]);
      setUploadError(null);
      if (textareaRef.current) {
        textareaRef.current.style.height = "auto";
      }
      setLastRead(id, sent.id);
      groupdmApi.markRead(id, sent.id).catch(() => {});
      setMessages((prev) => {
        if (prev.some((m) => m.id === sent.id)) return prev;
        return [...prev, sent];
      });
      // Kick a short follow-up poll so per-room replying indicators appear
      // promptly instead of waiting up to the 3s polling interval.
      const generation = pollGenerationRef.current;
      if (quickRefreshTimerRef.current) {
        clearTimeout(quickRefreshTimerRef.current);
      }
      quickRefreshTimerRef.current = setTimeout(() => {
        quickRefreshTimerRef.current = null;
        if (generation !== pollGenerationRef.current) return;
        groupdmApi
          .messages(id, PAGE_SIZE)
          .then((r) => {
            if (generation !== pollGenerationRef.current) return;
            setActiveAgents(r.activeAgents ?? []);
          })
          .catch(() => {});
      }, 400);
    } catch (e) {
      if (isServerRestartingError(e)) {
        setRestartConfirm(true);
        return;
      }
      setSendError(e instanceof Error ? e.message : t("gdm.sendFailed"));
    } finally {
      setSending(false);
    }
  }, [id, input, pendingFiles, sending, uploading, clearDraft, setPendingFiles, setUploadError, textareaRef, t]);

  const handleKeyDown = useCallback(
    (e: React.KeyboardEvent<HTMLTextAreaElement>) =>
      enterToSend(e, enterSends, () => void handleSend()),
    [enterSends, handleSend],
  );

  if (notFound) {
    return (
      <div className="flex min-h-full flex-col items-center justify-center gap-3 bg-app text-ink">
        <p className="text-ink-faint">{t("gdm.notFound")}</p>
        <button
          onClick={() => navigate("/")}
          className="rounded-[10px] border border-hairline bg-surface px-4 py-2 text-sm text-ink-dim transition-colors hover:bg-hover hover:text-ink"
        >
          {t("common.back")}
        </button>
      </div>
    );
  }

  if (!group) return null;

  const palette = [
    "text-blue-400",
    "text-emerald-400",
    "text-amber-400",
    "text-purple-400",
    "text-rose-400",
    "text-cyan-400",
    "text-orange-400",
    "text-pink-400",
  ];
  const agentColors = new Map<string, string>(
    group.members.map((m, i) => [m.agentId, palette[i % palette.length]]),
  );

  return (
    <div className="relative flex flex-col h-full bg-app text-ink" {...attachInput.dropZoneProps}>
      <DropOverlay active={attachInput.dragActive} disabled={sending} />
      {/* Header */}
      <header className="sticky top-0 z-40 flex h-[52px] shrink-0 items-center gap-2 border-b border-hairline bg-app/85 px-2 backdrop-blur sm:px-3">
        <button
          onClick={() => navigate("/")}
          className="flex h-8 w-8 shrink-0 items-center justify-center rounded-[10px] text-ink-dim transition-colors hover:bg-hover hover:text-ink lg:hidden"
          aria-label={t("common.back")}
        >
          <svg viewBox="0 0 20 20" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" className="h-5 w-5">
            <path d="M12.5 5l-5 5 5 5" />
          </svg>
        </button>
        <div className="flex shrink-0 -space-x-1.5">
          {group.members.slice(0, 3).map((m) => (
            <AgentAvatar key={m.agentId} agentId={m.agentId} name={m.agentName} size="xs" />
          ))}
        </div>
        <div className="min-w-0 flex-1">
          {editingName ? (
            <input
              ref={nameInputRef}
              type="text"
              value={nameInput}
              onChange={(e) => setNameInput(e.target.value)}
              onBlur={() => {
                const trimmed = nameInput.trim();
                setEditingName(false);
                if (trimmed && trimmed !== group.name) {
                  groupdmApi
                    .rename(group.id, trimmed)
                    .then(setGroup)
                    .catch((err) => console.error("Failed to rename group", err));
                }
              }}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  setNameInput(group.name);
                  setEditingName(false);
                } else if (e.key === "Enter" && !e.nativeEvent.isComposing) {
                  e.preventDefault();
                  (e.target as HTMLInputElement).blur();
                }
              }}
              className="w-full rounded-[10px] border border-hairline bg-raised px-1.5 py-0.5 text-[15px] font-semibold text-ink focus:border-copper focus:outline-none"
              aria-label={t("gdm.groupName")}
              maxLength={100}
            />
          ) : (
            <button
              type="button"
              className="w-full truncate border-none bg-transparent p-0 text-left text-[15px] font-semibold text-ink transition-colors hover:text-copper"
              onClick={() => {
                setNameInput(group.name);
                setEditingName(true);
              }}
              title={t("gdm.clickToRename")}
            >
              {group.name}
            </button>
          )}
          <div className="truncate text-[11px] text-ink-dim">
            {group.members.length <= 3
              ? group.members.map((m) => m.agentName).join(", ")
              : group.members.slice(0, 2).map((m) => m.agentName).join(", ") + `, +${group.members.length - 2}`}
          </div>
        </div>

        {/* Style selector */}
        <div className="shrink-0 relative">
          <button
            onClick={() => setShowStyleMenu((v) => !v)}
            className="cursor-pointer rounded-[10px] px-1.5 py-1 text-base leading-none text-ink-faint transition-colors hover:bg-hover hover:text-ink"
            title={t("gdm.styleTitle", {
              style:
                (group.style || "efficient") === "efficient"
                  ? t("gdm.styleEfficient")
                  : t("gdm.styleExpressive"),
            })}
          >
            {(group.style || "efficient") === "efficient" ? "⚡" : "💬"}
          </button>
          {showStyleMenu && (
            <>
              <div className="fixed inset-0 z-10" onClick={() => setShowStyleMenu(false)} />
              <div className="absolute right-0 top-full mt-1 z-20 min-w-[140px] rounded-[10px] border border-hairline bg-raised py-1 shadow-xl shadow-black/40">
                {(
                  [
                    ["efficient", `⚡ ${t("gdm.styleEfficient")}`],
                    ["expressive", `💬 ${t("gdm.styleExpressive")}`],
                  ] as const
                ).map(([value, label]) => (
                  <button
                    key={value}
                    onClick={async () => {
                      setShowStyleMenu(false);
                      if (value === (group.style || "efficient")) return;
                      try {
                        const updated = await groupdmApi.setStyle(group.id, value as GroupDMStyle);
                        setGroup(updated);
                      } catch (err) {
                        console.error("Failed to set style", err);
                      }
                    }}
                    className={`w-full cursor-pointer px-3 py-1.5 text-left text-xs transition-colors hover:bg-hover ${
                      value === (group.style || "efficient") ? "text-ink" : "text-ink-dim"
                    }`}
                  >
                    {label}
                  </button>
                ))}
              </div>
            </>
          )}
        </div>

        <ExternalMembersMenu group={group} onGroupChange={setGroup} />

        {/* Venue selector */}
        <div className="shrink-0 relative">
          <button
            onClick={() => setShowVenueMenu((v) => !v)}
            className="cursor-pointer rounded-[10px] px-1.5 py-1 text-base leading-none text-ink-faint transition-colors hover:bg-hover hover:text-ink"
            title={t("gdm.venueTitle", {
              venue:
                (group.venue || DEFAULT_GROUPDM_VENUE) === "colocated"
                  ? t("gdm.venueColocated")
                  : t("gdm.venueChatroom"),
            })}
          >
            {(group.venue || DEFAULT_GROUPDM_VENUE) === "colocated" ? "🏠" : "💻"}
          </button>
          {showVenueMenu && (
            <>
              <div className="fixed inset-0 z-10" onClick={() => setShowVenueMenu(false)} />
              <div className="absolute right-0 top-full mt-1 z-20 min-w-[200px] rounded-[10px] border border-hairline bg-raised py-1 shadow-xl shadow-black/40">
                {(
                  [
                    ["chatroom", `💻 ${t("gdm.venueChatroom")}`, t("gdm.venueChatroomHint")],
                    ["colocated", `🏠 ${t("gdm.venueColocated")}`, t("gdm.venueColocatedHint")],
                  ] as const
                ).map(([value, label, hint]) => (
                  <button
                    key={value}
                    onClick={async () => {
                      setShowVenueMenu(false);
                      if (value === (group.venue || DEFAULT_GROUPDM_VENUE)) return;
                      try {
                        const updated = await groupdmApi.setVenue(group.id, value as GroupDMVenue);
                        setGroup(updated);
                      } catch (err) {
                        console.error("Failed to set venue", err);
                      }
                    }}
                    className={`w-full cursor-pointer px-3 py-1.5 text-left text-xs transition-colors hover:bg-hover ${
                      value === (group.venue || DEFAULT_GROUPDM_VENUE) ? "text-ink" : "text-ink-dim"
                    }`}
                  >
                    <div>{label}</div>
                    <div className="text-[10px] text-ink-faint">{hint}</div>
                  </button>
                ))}
              </div>
            </>
          )}
        </div>

        {/* Cooldown setting */}
        <div className="shrink-0">
          {editingCooldown ? (
            <form
              className="flex items-center gap-1"
              onSubmit={async (e) => {
                e.preventDefault();
                const val = parseInt(cooldownInput, 10);
                if (isNaN(val) || val < 0) return;
                try {
                  const updated = await groupdmApi.setCooldown(group.id, val);
                  setGroup(updated);
                } catch (err) {
                  console.error("Failed to set cooldown", err);
                }
                setEditingCooldown(false);
              }}
            >
              <input
                type="number"
                min="0"
                value={cooldownInput}
                onChange={(e) => setCooldownInput(e.target.value)}
                className="w-16 rounded-[10px] border border-hairline bg-raised px-1.5 py-0.5 text-center text-xs text-ink focus:border-copper focus:outline-none"
                autoFocus
                onBlur={() => setEditingCooldown(false)}
              />
              <span className="text-[10px] text-ink-faint">s</span>
            </form>
          ) : (
            <button
              onClick={() => {
                setCooldownInput(String(group.cooldown || 50));
                setEditingCooldown(true);
              }}
              className="rounded-[10px] px-1.5 py-0.5 font-mono text-[10px] text-ink-faint transition-colors hover:text-ink"
              title={t("gdm.cooldownTitle")}
            >
              {group.cooldown || 50}s
            </button>
          )}
        </div>

        {/* Max hops setting */}
        <div className="shrink-0">
          {editingMaxHops ? (
            <form
              className="flex items-center gap-1"
              onSubmit={async (e) => {
                e.preventDefault();
                const raw = maxHopsInput.trim();
                const val = raw === "" ? 0 : parseInt(raw, 10);
                if (isNaN(val) || val < 0 || val > MAX_MAX_HOPS) return;
                try {
                  const updated = await groupdmApi.setMaxHops(group.id, val);
                  setGroup(updated);
                } catch (err) {
                  console.error("Failed to set max hops", err);
                }
                setEditingMaxHops(false);
              }}
            >
              <input
                type="number"
                min="0"
                max={MAX_MAX_HOPS}
                value={maxHopsInput}
                onChange={(e) => setMaxHopsInput(e.target.value)}
                placeholder={String(DEFAULT_MAX_HOPS)}
                aria-label={t("gdm.maxHops")}
                className="w-16 rounded-[10px] border border-hairline bg-raised px-1.5 py-0.5 text-center text-xs text-ink focus:border-copper focus:outline-none"
                autoFocus
                onBlur={() => setEditingMaxHops(false)}
              />
              <span className="text-[10px] text-ink-faint">{t("gdm.hopsUnit")}</span>
            </form>
          ) : (
            <button
              onClick={() => {
                setMaxHopsInput(group.maxHops ? String(group.maxHops) : "");
                setEditingMaxHops(true);
              }}
              className="rounded-[10px] px-1.5 py-0.5 font-mono text-[10px] text-ink-faint transition-colors hover:text-ink"
              title={t("gdm.maxHopsTitle")}
            >
              {group.maxHops || DEFAULT_MAX_HOPS}
              {t("gdm.hopsUnit")}
            </button>
          )}
        </div>

        <button
          onClick={() => {
            setClearError("");
            setShowClearDialog(true);
          }}
          className="rounded-[10px] p-2 text-ink-faint transition-colors hover:text-lamp-warn"
          title={t("gdm.clearHistoryTitle")}
        >
          <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="currentColor" className="w-5 h-5">
            <path d="M5.25 3A2.25 2.25 0 003 5.25v9.5A2.25 2.25 0 005.25 17h5.378a2.25 2.25 0 001.591-.659l4.122-4.122A2.25 2.25 0 0017 10.628V5.25A2.25 2.25 0 0014.75 3h-9.5zM4.5 5.25c0-.414.336-.75.75-.75h9.5c.414 0 .75.336.75.75v4.5H12.25a2.5 2.5 0 00-2.5 2.5v3.25h-4.5a.75.75 0 01-.75-.75v-9.5zm6.75 10.06v-3.06c0-.552.448-1 1-1h3.06l-4.06 4.06z" />
            <path d="M7.25 6.5a.75.75 0 000 1.5h5.5a.75.75 0 000-1.5h-5.5zM7.25 9.5a.75.75 0 000 1.5h1.5a.75.75 0 000-1.5h-1.5z" />
          </svg>
        </button>

        <button
          onClick={() => {
            setDeleteNotify(false);
            setDeleteError("");
            setShowDeleteDialog(true);
          }}
          className="rounded-[10px] p-2 text-ink-faint transition-colors hover:text-lamp-err"
          title={t("gdm.deleteGroup")}
        >
          <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="currentColor" className="w-5 h-5">
            <path fillRule="evenodd" d="M8.75 1A2.75 2.75 0 006 3.75v.443c-.795.077-1.584.176-2.365.298a.75.75 0 10.23 1.482l.149-.022.841 10.518A2.75 2.75 0 007.596 19h4.807a2.75 2.75 0 002.742-2.53l.841-10.519.149.023a.75.75 0 00.23-1.482A41.03 41.03 0 0014 4.193V3.75A2.75 2.75 0 0011.25 1h-2.5zM10 4c.84 0 1.673.025 2.5.075V3.75c0-.69-.56-1.25-1.25-1.25h-2.5c-.69 0-1.25.56-1.25 1.25v.325C8.327 4.025 9.16 4 10 4zM8.58 7.72a.75.75 0 00-1.5.06l.3 7.5a.75.75 0 101.5-.06l-.3-7.5zm4.34.06a.75.75 0 10-1.5-.06l-.3 7.5a.75.75 0 101.5.06l.3-7.5z" clipRule="evenodd" />
          </svg>
        </button>
      </header>

      {/* Messages */}
      <div ref={scrollContainerRef} className="relative flex-1 overflow-y-auto">
        <div className="mx-auto max-w-[760px] space-y-4 px-4 pt-4 pb-8">
          {hasMore && <LoadMoreButton onClick={loadOlderMessages} loading={loadingMoreRef.current} />}

          {messages.length === 0 && (
            <div className="py-16 text-center text-ink-faint">
              <p className="mb-1 text-lg text-ink-dim">{group.name}</p>
              <p className="text-sm">{t("dash.noMessagesYet")}</p>
            </div>
          )}

          {messages.map((msg) => (
            <GroupMessageRow key={msg.id} msg={msg} color={agentColors.get(msg.agentId)} />
          ))}

          {activeAgents.length > 0 && (
            <div
              role="status"
              aria-live="polite"
              className="flex items-center gap-2 pt-1 text-xs text-ink-dim"
            >
              <div className="flex shrink-0 -space-x-1.5">
                {activeAgents.slice(0, 3).map((a) => (
                  <AgentAvatar key={a.agentId} agentId={a.agentId} name={a.agentName} size="xs" />
                ))}
              </div>
              <span className="inline-flex items-center gap-1.5">
                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-copper" />
                <span>
                  {t("gdm.agentsReplying", {
                    names: activeAgents.map((a) => a.agentName).join(", "),
                  })}
                </span>
              </span>
            </div>
          )}
        </div>
      </div>

      {/* Composer */}
      <div className="sticky bottom-0 z-30 shrink-0 border-t border-hairline bg-app/92 backdrop-blur">
        <div className="mx-auto max-w-[760px] px-4 py-3">
          {sendError && <DismissibleError message={sendError} onDismiss={() => setSendError(null)} />}
          {uploadError && <DismissibleError message={uploadError} onDismiss={() => setUploadError(null)} />}
          <PendingAttachments files={pendingFiles} onRemove={removePendingFile} thumb={false} />
          <div className="flex items-end gap-2">
            <input
              ref={fileInputRef}
              type="file"
              multiple
              onChange={handleFileSelect}
              className="hidden"
            />
            <AttachButton onClick={() => fileInputRef.current?.click()} disabled={sending} />
            <div className="min-w-0 flex-1 rounded-xl border border-hairline bg-raised px-1 focus-within:border-copper/50">
              <textarea
                ref={textareaRef}
                value={input}
                onChange={(e) => setInput(e.target.value)}
                onInput={handleTextareaInput}
                onKeyDown={handleKeyDown}
                onPaste={attachInput.onPaste}
                placeholder={t("gdm.groupPlaceholder", {
                  key: enterSends ? "Enter" : "Ctrl+Enter",
                })}
                rows={1}
                className="max-h-[150px] w-full resize-none bg-transparent px-3 py-2 text-[14px] text-ink placeholder:text-ink-faint focus:outline-none"
              />
            </div>
            <SendButton
              onClick={() => void handleSend()}
              busy={uploading}
              disabled={(!input.trim() && pendingFiles.length === 0) || sending}
            />
          </div>
        </div>
      </div>

      {/* Clear history confirmation dialog */}
      <RestartSendConfirmDialog
        open={restartConfirm}
        busy={sending}
        onConfirm={() => {
          setRestartConfirm(false);
          void handleSend(true);
        }}
        onCancel={() => setRestartConfirm(false)}
      />
      {showClearDialog && (
        <div
          ref={clearDialogRef}
          tabIndex={-1}
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 outline-none"
          onClick={(e) => {
            if (e.target === e.currentTarget && !clearing) setShowClearDialog(false);
          }}
          onKeyDown={(e) => {
            if (e.key === "Escape" && !clearing) setShowClearDialog(false);
          }}
        >
          <div className="w-80 rounded-[10px] border border-hairline bg-raised p-5 shadow-xl shadow-black/50">
            <h3 className="mb-2 text-sm font-medium text-ink">{t("gdm.clearConfirmTitle")}</h3>
            <p className="mb-4 text-xs text-ink-dim">
              {t("gdm.clearConfirmBody", { name: group.name })}
            </p>
            {clearError && <p className="mb-3 text-xs text-lamp-err">{clearError}</p>}
            <div className="flex justify-end gap-2">
              <button
                onClick={() => setShowClearDialog(false)}
                disabled={clearing}
                className="rounded-[10px] px-3 py-1.5 text-xs text-ink-dim transition-colors hover:text-ink disabled:opacity-50"
              >
                {t("common.cancel")}
              </button>
              <button
                onClick={async () => {
                  setClearing(true);
                  setClearError("");
                  try {
                    await groupdmApi.clearMessages(group.id);
                    clearLastRead(group.id);
                    pollGenerationRef.current += 1;
                    setMessages([]);
                    setHasMore(false);
                    suppressAutoScrollRef.current = false;
                    setShowClearDialog(false);
                  } catch (e) {
                    setClearError(e instanceof Error ? e.message : t("gdm.clearFailed"));
                  } finally {
                    setClearing(false);
                  }
                }}
                disabled={clearing}
                className="rounded-[10px] border border-lamp-warn/50 bg-lamp-warn/10 px-3 py-1.5 text-xs text-lamp-warn transition-colors hover:bg-lamp-warn/20 disabled:opacity-50"
              >
                {clearing ? t("gdm.clearing") : t("gdm.clear")}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Delete confirmation dialog */}
      {showDeleteDialog && (
        <div
          ref={deleteDialogRef}
          tabIndex={-1}
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 outline-none"
          onClick={(e) => {
            if (e.target === e.currentTarget && !deleting) setShowDeleteDialog(false);
          }}
          onKeyDown={(e) => {
            if (e.key === "Escape" && !deleting) setShowDeleteDialog(false);
          }}
        >
          <div className="w-80 rounded-[10px] border border-hairline bg-raised p-5 shadow-xl shadow-black/50">
            <h3 className="mb-3 text-sm font-medium text-ink">
              {t("gdm.deleteConfirmTitle", { name: group.name })}
            </h3>
            <label className="mb-4 flex cursor-pointer select-none items-center gap-2 text-sm text-ink-dim">
              <input
                type="checkbox"
                checked={deleteNotify}
                onChange={(e) => setDeleteNotify(e.target.checked)}
                disabled={deleting}
                className="rounded border-hairline bg-surface accent-[color:var(--color-copper)]"
              />
              {t("dash.notifyMembers")}
            </label>
            {deleteError && <p className="mb-3 text-xs text-lamp-err">{deleteError}</p>}
            <div className="flex justify-end gap-2">
              <button
                onClick={() => setShowDeleteDialog(false)}
                disabled={deleting}
                className="rounded-[10px] px-3 py-1.5 text-xs text-ink-dim transition-colors hover:text-ink disabled:opacity-50"
              >
                {t("common.cancel")}
              </button>
              <button
                onClick={async () => {
                  setDeleting(true);
                  setDeleteError("");
                  try {
                    await groupdmApi.delete(group.id, deleteNotify);
                    navigate("/");
                  } catch (e) {
                    setDeleteError(e instanceof Error ? e.message : t("gdm.deleteFailed"));
                  } finally {
                    setDeleting(false);
                  }
                }}
                disabled={deleting}
                className="rounded-[10px] border border-lamp-err/50 bg-lamp-err/10 px-3 py-1.5 text-xs text-lamp-err transition-colors hover:bg-lamp-err/20 disabled:opacity-50"
              >
                {deleting ? t("gdm.deleting") : t("gdm.delete")}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

const GroupMessageRow = memo(function GroupMessageRow({
  msg,
  color,
}: {
  msg: GroupMessage;
  color?: string;
}) {
  const t = useT();
  const isUser = msg.agentId === USER_SENDER_ID;
  if (isUser) {
    return (
      <div className="flex justify-end">
        <div className="min-w-0 max-w-[85%] rounded-2xl rounded-br-md border border-copper/25 bg-raised px-3.5 py-2.5 text-[14px] text-ink lg:max-w-[70%]">
          {msg.attachments && msg.attachments.length > 0 && (
            <AttachmentList attachments={msg.attachments} isUser />
          )}
          <MessageContent
            messageId={msg.id}
            content={msg.content}
            isUser
            timestamp={msg.timestamp}
          />
        </div>
      </div>
    );
  }
  const mentionsUser = msg.mentions?.includes(USER_SENDER_ID) ?? false;
  return (
    <div
      className={`flex gap-3${mentionsUser ? " -mx-2 rounded-xl border-l-2 border-copper/60 bg-copper/5 px-2 py-1.5" : ""}`}
    >
      <AgentAvatar
        agentId={msg.agentId}
        name={msg.agentName}
        size="xs"
        className="mt-0.5 shrink-0"
      />
      <div className="min-w-0 flex-1">
        <div className="mb-1 flex items-baseline gap-2">
          <span className={`text-[13px] font-semibold ${color ?? "text-ink"}`}>
            {msg.agentName}
          </span>
          {isExternalId(msg.agentId) && (
            <span className="rounded-full border border-copper/40 px-1.5 font-mono text-[10px] text-copper">
              {t("xa.badge")}
            </span>
          )}
          <span className="font-mono text-[11px] text-ink-faint">{formatTime(msg.timestamp)}</span>
          {mentionsUser && (
            <span
              className="rounded-full bg-copper/15 px-1.5 font-mono text-[10px] text-copper"
              title={t("dash.mentionsYou")}
            >
              @you
            </span>
          )}
        </div>
        {msg.attachments && msg.attachments.length > 0 && (
          <AttachmentList attachments={msg.attachments} isUser={false} />
        )}
        {msg.content && (
          <div className="text-[14px] text-ink">
            <MessageContent
              messageId={msg.id}
              content={msg.content}
              isUser={false}
              timestamp={msg.timestamp}
              showTime={false}
            />
          </div>
        )}
      </div>
    </div>
  );
});
