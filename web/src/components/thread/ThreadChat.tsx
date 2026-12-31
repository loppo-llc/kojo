import { memo, useEffect, useRef, useState, useCallback } from "react";
import { useParams, useNavigate, useSearchParams } from "react-router";
import {
  threadApi,
  USER_SENDER_ID,
  setThreadLastRead,
  type ThreadInfo,
  type ThreadMessage,
  type ThreadLive,
} from "../../lib/threadApi";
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
  StopButton,
  enterToSend,
} from "../chatComposer";
import { AgentAvatar } from "../agent/AgentAvatar";
import { AttachmentList, MessageContent, CollapsedToolUses } from "../agent/ChatMessage";
import { ThinkingBlock } from "../agent/StreamingMessage";
import { Lamp } from "../ui/Lamp";
import { agentApi } from "../../lib/agentApi";
import { estimateTurnCost } from "../../lib/pricing";
import { useT } from "../../lib/i18n";
import { GoalControls } from "../GoalControls";
import { RestartSendConfirmDialog } from "../ui/RestartSendConfirmDialog";
import { isServerRestartingError } from "../../lib/restartError";

const PAGE_SIZE = 50;

export function ThreadChat() {
  const t = useT();
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  // Draft mode: /threads/new?agent=<id> renders the chat for a not-yet-created
  // thread. The thread is only created (POST /api/v1/threads) when the first
  // message is sent, so a mis-click never leaves an empty thread behind.
  const draftAgentId = searchParams.get("agent");
  const isDraft = !id;

  const [thread, setThread] = useState<ThreadInfo | null>(null);
  const [messages, setMessages] = useState<ThreadMessage[]>([]);
  const [hasMore, setHasMore] = useState(false);

  const { scrollContainerRef, suppressAutoScrollRef, scrollRestoreRef } =
    useChatScroll(messages, id);
  const fetchOlder = useCallback(
    (oldestId: string) => threadApi.messages(id!, PAGE_SIZE, oldestId),
    [id],
  );
  const { loadOlderMessages, loadingMoreRef } = useChatPagination<ThreadMessage>({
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
  const [goalMode, setGoalMode] = useState(false);
  const [goalBudget, setGoalBudget] = useState("");
  useEffect(() => {
    setGoalMode(false);
    setGoalBudget("");
  }, [id, draftAgentId]);
  const [threadAgentTool, setThreadAgentTool] = useState("");
  const [threadAgentModel, setThreadAgentModel] = useState<string | undefined>(undefined);

  const [editingName, setEditingName] = useState(false);
  const [nameInput, setNameInput] = useState("");
  const nameInputRef = useRef<HTMLInputElement>(null);

  const [showArchiveDialog, setShowArchiveDialog] = useState(false);
  const [archiving, setArchiving] = useState(false);
  const [archiveError, setArchiveError] = useState("");
  const archiveDialogRef = useRef<HTMLDivElement>(null);

  const { input, setInput, clearDraft } = useDraftInput("thread-draft", id ?? draftAgentId ?? undefined);
  const draftThreadRef = useRef<{ agentId: string; id: string } | null>(null);
  const currentDraftAgentRef = useRef<string | null>(draftAgentId);
  useEffect(() => {
    currentDraftAgentRef.current = draftAgentId;
    return () => {
      currentDraftAgentRef.current = null;
    };
  }, [draftAgentId]);

  const [sending, setSending] = useState(false);
  const [sendError, setSendError] = useState<string | null>(null);
  const [restartConfirm, setRestartConfirm] = useState<{ command?: string } | null>(null);
  const { textareaRef, resize: handleTextareaInput } = useAutoGrowTextarea(input);
  const [enterSends] = useEnterSends();
  const pollGenerationRef = useRef(0);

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
  } = useFileUpload(undefined, id ?? `draft:${draftAgentId ?? ""}`);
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
    if (showArchiveDialog) archiveDialogRef.current?.focus();
  }, [showArchiveDialog]);

  useEffect(() => {
    pollGenerationRef.current += 1;
    setThread(null);
    setMessages([]);
    setHasMore(false);
    setNotFound(false);
    setEditingName(false);
    setShowArchiveDialog(false);
    setArchiving(false);
    setArchiveError("");
    setPendingFiles([]);
    setUploadError(null);
    draftThreadRef.current = null;
  }, [id, draftAgentId, setPendingFiles, setUploadError]);

  // Load thread metadata
  useEffect(() => {
    if (!id) return;
    threadApi.get(id).then(setThread).catch((e) => {
      if (e instanceof Error && e.message.startsWith("404")) {
        setNotFound(true);
      }
    });
  }, [id]);

  // Draft mode: synthesize a thread header from the target agent
  useEffect(() => {
    if (!isDraft) return;
    if (!draftAgentId) {
      setNotFound(true);
      return;
    }
    let cancelled = false;
    agentApi
      .get(draftAgentId)
      .then((a) => {
        if (cancelled) return;
        setThread({
          id: "",
          agentId: a.id,
          agentName: a.name,
          name: a.name,
          sessionKey: "",
          createdAt: "",
          updatedAt: "",
        });
        setThreadAgentModel(a.model);
        setThreadAgentTool(a.tool);
      })
      .catch(() => {
        if (!cancelled) setNotFound(true);
      });
    return () => {
      cancelled = true;
    };
  }, [isDraft, draftAgentId]);

  // Resolve the thread agent's tool and model
  const threadAgentId = thread?.agentId ?? "";
  useEffect(() => {
    if (!threadAgentId) {
      setThreadAgentTool("");
      setThreadAgentModel(undefined);
      return;
    }
    let cancelled = false;
    agentApi
      .get(threadAgentId)
      .then((a) => {
        if (!cancelled) {
          setThreadAgentModel(a.model);
          setThreadAgentTool(a.tool);
        }
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [threadAgentId]);

  // Poll for messages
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
      threadApi
        .messages(id, PAGE_SIZE)
        .then((r) => {
          if (generation !== pollGenerationRef.current) return;
          const head = r.messages.length > 0 ? r.messages[r.messages.length - 1].id : "";
          if (head !== lastHeadRef.current) {
            threadApi
              .get(id)
              .then((th) => {
                if (generation !== pollGenerationRef.current) return;
                lastHeadRef.current = head;
                setThread(th);
              })
              .catch(() => {});
          }
          if (head && head !== lastMarkedReadRef.current) {
            threadApi
              .markRead(id, head)
              .then(() => {
                lastMarkedReadRef.current = head;
              })
              .catch(() => {});
          }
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
            setThreadLastRead(id, r.messages[r.messages.length - 1].id);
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

  const lastMsg = messages.length > 0 ? messages[messages.length - 1] : null;
  const pendingThreadHead = lastMsg?.agentId === USER_SENDER_ID ? lastMsg.id : null;
  const [settledThreadHead, setSettledThreadHead] = useState<string | null>(null);
  const awaitingReply =
    pendingThreadHead !== null && pendingThreadHead !== settledThreadHead;
  useEffect(() => setSettledThreadHead(null), [id]);

  const awaitingHeadRef = useRef<string | null>(null);
  awaitingHeadRef.current = awaitingReply && lastMsg ? lastMsg.id : null;

  // Rewind ("undo send")
  const messagesRef = useRef(messages);
  messagesRef.current = messages;
  const inputRef = useRef(input);
  inputRef.current = input;
  const handleRewind = useCallback(
    async (msgId: string) => {
      if (!id) return;
      const threadId = id;
      const snapshot = messagesRef.current;
      const idx = snapshot.findIndex((m) => m.id === msgId);
      if (idx < 0) return;
      const restored = snapshot[idx].content ?? "";
      const didRestore = !!restored && !inputRef.current.trim();
      if (didRestore) {
        inputRef.current = restored;
        setInput(restored);
      }
      pollGenerationRef.current += 1;
      const startGeneration = pollGenerationRef.current;
      setMessages(snapshot.slice(0, idx));
      let failure: unknown;
      try {
        await threadApi.rewindToMessage(threadId, msgId);
      } catch (e) {
        failure = e;
      }
      if (startGeneration !== pollGenerationRef.current) {
        if (failure) throw failure;
        return;
      }
      pollGenerationRef.current += 1;
      const generation = pollGenerationRef.current;
      try {
        const [fresh, freshThread] = await Promise.all([
          threadApi.messages(threadId, PAGE_SIZE),
          threadApi.get(threadId).catch(() => null),
        ]);
        if (generation === pollGenerationRef.current) {
          if (freshThread) setThread(freshThread);
          setMessages((prev) => reuseUnchangedMessages(prev, fresh.messages));
          setHasMore(fresh.hasMore);
          if (
            didRestore &&
            fresh.messages.some((m) => m.id === msgId) &&
            inputRef.current === restored
          ) {
            inputRef.current = "";
            setInput("");
          }
        }
      } catch (e) {
        if (!failure) failure = e;
        else console.error(e);
      }
      if (failure) throw failure;
    },
    [id, setInput],
  );
  const canRewind = !isDraft && !awaitingReply && !sending;

  // Live progress polling while a turn is in flight
  const [threadLive, setThreadLive] = useState<ThreadLive | null>(null);
  useEffect(() => {
    setThreadLive(null);
    if (!id || !awaitingReply) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | null = null;
    let sawActive = false;
    let inactivePolls = 0;
    const awaitedHead = pendingThreadHead;
    const poll = () => {
      threadApi
        .live(id)
        .then(
          (live) => {
            if (cancelled) return;
            setThreadLive(live);
            if (live.active) {
              sawActive = true;
              inactivePolls = 0;
            } else {
              inactivePolls++;
              if (sawActive || inactivePolls >= 2) {
                setSettledThreadHead(awaitedHead);
              }
            }
          },
          () => {},
        )
        .finally(() => {
          if (!cancelled) timer = setTimeout(poll, 1000);
        });
    };
    poll();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [id, awaitingReply, pendingThreadHead]);

  const handleSend = useCallback(
    async (command?: string, allowDuringRestart = false) => {
      const files = command === undefined ? pendingFiles : [];
      const text =
        command ??
        (goalMode && !awaitingReply && input.trim()
          ? "!goal " + (goalBudget ? "--tokens " + goalBudget + " " : "") + input.trim()
          : input.trim());
      if ((!text && files.length === 0) || sending) return;
      if (uploading && command === undefined) return;
      if (!id && !isDraft) return;
      if (isDraft && !draftAgentId) return;
      setSending(true);
      if (command === undefined) setGoalMode(false);
      setSendError(null);
      try {
        if (awaitingReply && !isDraft && id && files.length === 0) {
          try {
            const sent = allowDuringRestart
              ? await threadApi.steer(id, text, true)
              : await threadApi.steer(id, text);
            if (command === undefined) clearDraft();
            if (command === undefined) setPendingFiles([]);
            setUploadError(null);
            if (textareaRef.current) textareaRef.current.style.height = "auto";
            setThreadLastRead(id, sent.id);
            threadApi.markRead(id, sent.id).catch(() => {});
            setMessages((prev) => {
              if (prev.some((m) => m.id === sent.id)) return prev;
              return [...prev, sent];
            });
            return;
          } catch (e) {
            if (isServerRestartingError(e)) {
              setRestartConfirm({ command });
              return;
            }
            const message = e instanceof Error ? e.message : String(e);
            if (/^502:.*delivery_uncertain/.test(message)) {
              if (command === undefined) clearDraft();
              setSendError(t("gdm.steerDeliveryUncertain"));
              return;
            }
            if (!/^409:/.test(message)) {
              setSendError(e instanceof Error ? message : t("gdm.steerFailed"));
              return;
            }
          }
        }
        let targetId = id;
        const sendAgentId = draftAgentId;
        if (isDraft) {
          let threadId =
            draftThreadRef.current?.agentId === sendAgentId ? draftThreadRef.current.id : null;
          if (!threadId) {
            const created = await threadApi.create(sendAgentId!);
            if (currentDraftAgentRef.current !== sendAgentId) {
              threadApi.archive(created.id).catch(() => {});
              return;
            }
            draftThreadRef.current = { agentId: sendAgentId!, id: created.id };
            threadId = created.id;
          }
          targetId = threadId;
        }
        const sent = allowDuringRestart
          ? await threadApi.sendMessage(
              targetId!,
              text,
              files.length > 0 ? files : undefined,
              true,
            )
          : await threadApi.sendMessage(
              targetId!,
              text,
              files.length > 0 ? files : undefined,
            );
        if (command === undefined) clearDraft();
        if (command === undefined) setPendingFiles([]);
        setUploadError(null);
        if (textareaRef.current) {
          textareaRef.current.style.height = "auto";
        }
        setThreadLastRead(targetId!, sent.id);
        threadApi.markRead(targetId!, sent.id).catch(() => {});
        if (isDraft) {
          if (currentDraftAgentRef.current === sendAgentId) {
            navigate(`/threads/${targetId}`, { replace: true });
          }
          return;
        }
        setMessages((prev) => {
          if (prev.some((m) => m.id === sent.id)) return prev;
          return [...prev, sent];
        });
      } catch (e) {
        if (isServerRestartingError(e)) {
          setRestartConfirm({ command });
          return;
        }
        setSendError(e instanceof Error ? e.message : t("gdm.sendFailed"));
      } finally {
        setSending(false);
      }
    },
    [
      goalBudget,
      goalMode,
      id,
      isDraft,
      draftAgentId,
      navigate,
      input,
      pendingFiles,
      sending,
      uploading,
      awaitingReply,
      clearDraft,
      setPendingFiles,
      setUploadError,
      textareaRef,
      t,
    ],
  );

  const handleStop = useCallback(() => {
    if (!id) return;
    const is409 = (e: unknown) =>
      /^409:/.test(e instanceof Error ? e.message : String(e));
    const head = awaitingHeadRef.current;
    threadApi.stop(id).catch((e) => {
      if (!is409(e)) {
        console.error("Failed to stop thread turn", e);
        return;
      }
      setTimeout(() => {
        if (head === null || awaitingHeadRef.current !== head) return;
        threadApi.stop(id).catch((e2) => {
          if (!is409(e2)) console.error("Failed to stop thread turn", e2);
        });
      }, 1000);
    });
  }, [id]);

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

  if (!thread) return null;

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
        <AgentAvatar agentId={thread.agentId} name={thread.agentName} size="xs" />
        <div className="min-w-0 flex-1">
          {isDraft ? (
            <div className="w-full truncate text-left text-[15px] font-semibold text-ink">
              {thread.name}
            </div>
          ) : editingName ? (
            <input
              ref={nameInputRef}
              type="text"
              value={nameInput}
              onChange={(e) => setNameInput(e.target.value)}
              onBlur={() => {
                const trimmed = nameInput.trim();
                setEditingName(false);
                if (trimmed && trimmed !== thread.name) {
                  threadApi
                    .rename(thread.id, trimmed)
                    .then(setThread)
                    .catch((err) => console.error("Failed to rename thread", err));
                }
              }}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  setNameInput(thread.name);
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
                setNameInput(thread.name);
                setEditingName(true);
              }}
              title={t("gdm.clickToRename")}
            >
              {thread.name}
            </button>
          )}
          <div className="truncate text-[11px] text-ink-dim">{thread.agentName}</div>
        </div>
        <button
          onClick={() =>
            navigate(`/agents/${thread.agentId}/data`, {
              state: { kojoFileBrowser: "root", kojoFileBrowserDepth: 0 },
            })
          }
          className="rounded-[10px] p-2 text-ink-faint transition-colors hover:text-ink"
          title={t("chat.dataFolder")}
          aria-label={t("chat.dataFolder")}
        >
          <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="currentColor" className="w-5 h-5">
            <path d="M3.75 3A1.75 1.75 0 002 4.75v1.5c0 .199.034.39.096.568A1.75 1.75 0 002 8.25v7A1.75 1.75 0 003.75 17h12.5A1.75 1.75 0 0018 15.25v-7a1.75 1.75 0 00-.096-.932c.062-.179.096-.37.096-.568v-1.5A1.75 1.75 0 0016.25 3h-4.086a1.75 1.75 0 01-1.237-.513l-.707-.707A1.75 1.75 0 009.086 1.28L8.914 1.28H3.75z" />
          </svg>
        </button>
        {!isDraft && (
          <button
            onClick={() => {
              setArchiveError("");
              setShowArchiveDialog(true);
            }}
            className="rounded-[10px] p-2 text-ink-faint transition-colors hover:text-lamp-err"
            title={t("gdm.archiveThread")}
            aria-label={t("gdm.archiveThread")}
          >
            <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="currentColor" className="w-5 h-5">
              <path d="M2 4.75A.75.75 0 012.75 4h14.5a.75.75 0 01.75.75v1.5a.75.75 0 01-.75.75H2.75A.75.75 0 012 6.25v-1.5z" />
              <path fillRule="evenodd" d="M3.5 8.5h13V15a1.5 1.5 0 01-1.5 1.5H5A1.5 1.5 0 013.5 15V8.5zM8 11a.75.75 0 000 1.5h4a.75.75 0 000-1.5H8z" clipRule="evenodd" />
            </svg>
          </button>
        )}
      </header>

      {/* Messages */}
      <div ref={scrollContainerRef} className="relative flex-1 overflow-y-auto">
        <div className="mx-auto max-w-[760px] space-y-4 px-4 pt-4 pb-8">
          {hasMore && <LoadMoreButton onClick={loadOlderMessages} loading={loadingMoreRef.current} />}

          {messages.length === 0 && (
            <div className="py-16 text-center text-ink-faint">
              <p className="mb-1 text-lg text-ink-dim">{thread.name}</p>
              <p className="text-sm">{t("dash.noMessagesYet")}</p>
            </div>
          )}

          {messages.map((msg) => (
            <ThreadMessageRow
              key={msg.id}
              msg={msg}
              fallbackModel={msg.usage && !msg.model ? threadAgentModel : undefined}
              onRewind={canRewind && msg.agentId === USER_SENDER_ID && msg.id ? handleRewind : undefined}
            />
          ))}

          {awaitingReply && (() => {
            const live = threadLive?.active ? threadLive : null;
            const hasProgress =
              !!live &&
              (!!live.status || !!live.thinking || !!live.text || (live.toolUses?.length ?? 0) > 0);
            if (!hasProgress) {
              return (
                <div className="flex items-center gap-3" aria-live="polite">
                  <div className="flex gap-3">
                    <AgentAvatar agentId={thread.agentId} name={thread.agentName} size="xs" className="mt-0.5 shrink-0" />
                  </div>
                  <span className="text-[13px] italic text-ink-faint">{t("gdm.replying")}</span>
                  {live?.model && (
                    <span className="font-mono text-[10px] text-ink-faint">
                      {live.model}
                      {live.effort ? ` · ${live.effort}` : ""}
                    </span>
                  )}
                </div>
              );
            }
            return (
              <div className="flex gap-3" aria-live="polite">
                <AgentAvatar agentId={thread.agentId} name={thread.agentName} size="xs" className="mt-0.5 shrink-0" />
                <div className="min-w-0 flex-1">
                  <div className="mb-1 flex items-center gap-2">
                    <span className="text-[13px] font-semibold text-ink">{thread.agentName}</span>
                    <span className="flex items-center gap-1.5 font-mono text-[11px] text-ink-faint">
                      <Lamp state="warn" pulse size={6} />
                      {live!.status === "compacting" ? t("gdm.compacting") : t("gdm.replying")}
                    </span>
                    {live!.model && (
                      <span className="font-mono text-[10px] text-ink-faint">
                        {live!.model}
                        {live!.effort ? ` · ${live!.effort}` : ""}
                      </span>
                    )}
                  </div>
                  {live!.thinking && <ThinkingBlock text={live!.thinking} streaming={!live!.text} />}
                  {live!.text && (
                    <div className="text-[14px] text-ink">
                      <MessageContent
                        messageId="live"
                        content={live!.text}
                        isUser={false}
                        timestamp=""
                        showTime={false}
                      />
                    </div>
                  )}
                  {live!.toolUses && live!.toolUses.length > 0 && (
                    <CollapsedToolUses toolUses={live!.toolUses} />
                  )}
                </div>
              </div>
            );
          })()}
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
            {threadAgentTool === "codex" && (
              <GoalControls
                agentId={thread.agentId}
                sessionKey={thread.sessionKey || null}
                enabled={goalMode}
                onToggle={setGoalMode}
                budget={goalBudget}
                onBudget={setGoalBudget}
                running={awaitingReply}
                onCommand={(command) => void handleSend(command)}
              />
            )}
            <div className="min-w-0 flex-1 rounded-xl border border-hairline bg-raised px-1 focus-within:border-copper/50">
              <textarea
                ref={textareaRef}
                value={input}
                onChange={(e) => setInput(e.target.value)}
                onInput={handleTextareaInput}
                onKeyDown={handleKeyDown}
                onPaste={attachInput.onPaste}
                placeholder={
                  awaitingReply
                    ? t("gdm.steerPlaceholder", { key: enterSends ? "Enter" : "Ctrl+Enter" })
                    : t("gdm.threadPlaceholder", { key: enterSends ? "Enter" : "Ctrl+Enter" })
                }
                rows={1}
                className="max-h-[150px] w-full resize-none bg-transparent px-3 py-2 text-[14px] text-ink placeholder:text-ink-faint focus:outline-none"
              />
            </div>
            {awaitingReply && !isDraft && <StopButton onClick={handleStop} />}
            <SendButton
              onClick={() => void handleSend()}
              busy={uploading}
              disabled={(!input.trim() && pendingFiles.length === 0) || sending}
            />
          </div>
        </div>
      </div>

      {/* Archive confirmation dialog */}
      <RestartSendConfirmDialog
        open={restartConfirm !== null}
        busy={sending}
        onConfirm={() => {
          const cmd = restartConfirm?.command;
          setRestartConfirm(null);
          void handleSend(cmd, true);
        }}
        onCancel={() => setRestartConfirm(null)}
      />
      {showArchiveDialog && (
        <div
          ref={archiveDialogRef}
          tabIndex={-1}
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 outline-none"
          onClick={(e) => {
            if (e.target === e.currentTarget && !archiving) setShowArchiveDialog(false);
          }}
          onKeyDown={(e) => {
            if (e.key === "Escape" && !archiving) setShowArchiveDialog(false);
          }}
        >
          <div className="w-80 rounded-[10px] border border-hairline bg-raised p-5 shadow-xl shadow-black/50">
            <h3 className="mb-2 text-sm font-medium text-ink">
              {t("gdm.archiveConfirmTitle", { name: thread.name })}
            </h3>
            <p className="mb-4 text-xs text-ink-dim">{t("gdm.archiveConfirmBody")}</p>
            {archiveError && <p className="mb-3 text-xs text-lamp-err">{archiveError}</p>}
            <div className="flex justify-end gap-2">
              <button
                onClick={() => setShowArchiveDialog(false)}
                disabled={archiving}
                className="rounded-[10px] px-3 py-1.5 text-xs text-ink-dim transition-colors hover:text-ink disabled:opacity-50"
              >
                {t("common.cancel")}
              </button>
              <button
                onClick={async () => {
                  setArchiving(true);
                  setArchiveError("");
                  try {
                    await threadApi.archive(thread.id);
                    navigate("/");
                  } catch (e) {
                    setArchiveError(e instanceof Error ? e.message : t("gdm.archiveFailed"));
                  } finally {
                    setArchiving(false);
                  }
                }}
                disabled={archiving}
                className="rounded-[10px] border border-lamp-err/50 bg-lamp-err/10 px-3 py-1.5 text-xs text-lamp-err transition-colors hover:bg-lamp-err/20 disabled:opacity-50"
              >
                {archiving ? t("gdm.archiving") : t("gdm.archive")}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

const ThreadMessageRow = memo(function ThreadMessageRow({
  msg,
  fallbackModel,
  onRewind,
}: {
  msg: ThreadMessage;
  fallbackModel?: string;
  onRewind?: (msgId: string) => Promise<void>;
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
            onRewind={onRewind}
          />
        </div>
      </div>
    );
  }
  return (
    <div className="flex gap-3">
      <AgentAvatar
        agentId={msg.agentId}
        name={msg.agentName}
        size="xs"
        className="mt-0.5 shrink-0"
      />
      <div className="min-w-0 flex-1">
        <div className="mb-1 flex items-baseline gap-2">
          <span className="text-[13px] font-semibold text-blue-400">
            {msg.agentName || msg.agentId}
          </span>
          <span className="font-mono text-[11px] text-ink-faint">{formatTime(msg.timestamp)}</span>
          {msg.model && (
            <span className="font-mono text-[10px] text-ink-faint">
              {msg.model}
              {msg.effort ? ` · ${msg.effort}` : ""}
            </span>
          )}
          {msg.interrupted && (
            <span
              className="rounded-full border border-hairline px-1.5 font-mono text-[10px] text-ink-faint"
              title={t("gdm.interruptedTitle")}
            >
              {t("gdm.interrupted")}
            </span>
          )}
        </div>
        {msg.thinking && <ThinkingBlock text={msg.thinking} />}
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
        {msg.toolUses && msg.toolUses.length > 0 && (
          <CollapsedToolUses toolUses={msg.toolUses} />
        )}
        {msg.usage && msg.usage.inputTokens != null && (
          <ThreadUsageLine usage={msg.usage} model={msg.model || fallbackModel} />
        )}
      </div>
    </div>
  );
});

function ThreadUsageLine({
  usage,
  model,
}: {
  usage: NonNullable<ThreadMessage["usage"]>;
  model?: string;
}) {
  const cacheRead = usage.cacheReadInputTokens ?? 0;
  const cacheWrite = usage.cacheCreationInputTokens ?? 0;
  const cost = estimateTurnCost(model, usage);
  return (
    <div className="mt-1 font-mono text-[11px] text-ink-faint">
      {usage.inputTokens.toLocaleString()}&rarr;{usage.outputTokens.toLocaleString()} tokens
      {(cacheRead > 0 || cacheWrite > 0) && (
        <>
          {" "}
          (cache {cacheRead.toLocaleString()}r/{cacheWrite.toLocaleString()}w)
        </>
      )}
      {cost != null && <> &middot; &asymp;${cost.toFixed(4)}</>}
    </div>
  );
}
