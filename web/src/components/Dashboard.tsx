import { useEffect, useRef, useState } from "react";
import { useLocation, useNavigate } from "react-router";
import { api, type SessionInfo } from "../lib/api";
import { agentApi, isTurnErrorPreview, type AgentInfo } from "../lib/agentApi";
import { groupdmApi, getLastRead, type GroupDMInfo, type UnreadInfo } from "../lib/groupdmApi";
import { threadApi, getThreadLastRead, type ThreadInfo, type ThreadUnreadInfo } from "../lib/threadApi";
import { peersApi, type PeerInfo } from "../lib/peerApi";
import { AgentAvatar } from "./agent/AgentAvatar";
import { TransferSkipsNotice } from "./agent/TransferSkipsNotice";
import { usePushNotifications } from "../hooks/usePushNotifications";
import { useCollapsedSet } from "../hooks/useCollapsedSet";
import { errMsg } from "../lib/utils";
import { supportsEffort } from "../lib/toolModels";
import { useT } from "../lib/i18n";
import { useSafety } from "../lib/safety";
import { Header } from "./ui/Header";
import { Lamp, type LampState } from "./ui/Lamp";
import { Chip } from "./ui/Chip";
import { RelTime } from "./ui/RelTime";
import { Button } from "./ui/Button";
import { externalAgentApi, type ExternalAgent } from "../lib/externalAgentApi";

function sessionLampState(s: SessionInfo): LampState {
  if (s.status === "running") return "run";
  if (s.exitCode !== undefined && s.exitCode !== 0) return "err";
  return "off";
}

interface SessionGroup {
  key: string;
  tool: string;
  workDir: string;
  primary: SessionInfo;
  others: SessionInfo[];
}

function groupSessions(sessions: SessionInfo[]): SessionGroup[] {
  const sorted = [...sessions]
    .filter((s) => !s.internal)
    .sort((a, b) => {
      const diff = new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime();
      if (diff !== 0 && !Number.isNaN(diff)) return diff;
      return a.id.localeCompare(b.id);
    });

  const map = new Map<string, SessionInfo[]>();
  for (const s of sorted) {
    // Bucket by (peer, tool, workDir) so a remote-peer claude
    // session in /home/me doesn't merge with a local Hub claude
    // session in the same path — different hosts, different
    // filesystem semantics. Empty peer is the local Hub.
    const key = `${s.peer ?? ""}:${s.tool}:${s.workDir}`;
    const list = map.get(key);
    if (list) list.push(s);
    else map.set(key, [s]);
  }

  const groups: SessionGroup[] = [];
  for (const [key, list] of map) {
    const running = list.filter((s) => s.status === "running");
    const rest = list.filter((s) => s.status !== "running");
    const ordered = [...running, ...rest];
    groups.push({
      key,
      tool: ordered[0].tool,
      workDir: ordered[0].workDir,
      primary: ordered[0],
      others: ordered.slice(1),
    });
  }

  groups.sort((a, b) => {
    const aRunning = a.primary.status === "running" ? 1 : 0;
    const bRunning = b.primary.status === "running" ? 1 : 0;
    if (aRunning !== bRunning) return bRunning - aRunning;
    const diff = new Date(b.primary.createdAt).getTime() - new Date(a.primary.createdAt).getTime();
    if (diff !== 0 && !Number.isNaN(diff)) return diff;
    return a.key.localeCompare(b.key);
  });

  return groups;
}

interface DashboardProps {
  /**
   * "page" (default) is the standalone full-page list. "sidebar" is the
   * persistent left pane of the lg+ two-pane shell: identical markup below
   * lg (so 390px behavior is byte-identical), with lg: overrides for a
   * full-width compact column and an active-row highlight derived from the
   * current route. The active/compact styling is applied only via lg:
   * utilities, so nothing changes below the lg boundary.
   */
  variant?: "page" | "sidebar";
}

export function Dashboard({ variant = "page" }: DashboardProps) {
  const t = useT();
  const location = useLocation();
  const sidebar = variant === "sidebar";
  // Active row is derived from the URL so it survives remounts and stays in
  // sync with the detail pane. Only meaningful in the sidebar (lg+), and the
  // highlight is applied through lg: classes so mobile markup is untouched.
  const activeAgentId = location.pathname.match(/^\/agents\/([^/]+)/)?.[1] ?? null;
  const activeThreadId = location.pathname.match(/^\/threads\/([^/]+)/)?.[1] ?? null;
  const activeGroupId = location.pathname.match(/^\/groupdms\/([^/]+)/)?.[1] ?? null;
  const activeSessionId = location.pathname.match(/^\/session\/([^/]+)/)?.[1] ?? null;
  // Reserve a 2px left edge on every sidebar row (transparent when inactive)
  // so switching the active row never shifts row content horizontally.
  const rowEdge = (active: boolean) =>
    sidebar ? (active ? " lg:border-l-2 lg:border-copper lg:bg-hover" : " lg:border-l-2 lg:border-l-transparent") : "";
  const [sessions, setSessions] = useState<SessionInfo[]>([]);
  const [allAgents, setAgents] = useState<AgentInfo[]>([]);
  const [allGroupDMs, setGroupDMs] = useState<GroupDMInfo[]>([]);
  const [allThreads, setThreads] = useState<ThreadInfo[]>([]);
  const [unreadByRoom, setUnreadByRoom] = useState<Map<string, UnreadInfo>>(new Map());
  const [unreadByThread, setUnreadByThread] = useState<Map<string, ThreadUnreadInfo>>(new Map());
  const [cronPaused, setCronPaused] = useState(false);
  const [showCreateGroupDialog, setShowCreateGroupDialog] = useState(false);
  const [newGroupName, setNewGroupName] = useState("");
  const [newGroupMemberIds, setNewGroupMemberIds] = useState<Set<string>>(new Set());
  const [newGroupNotifyMembers, setNewGroupNotifyMembers] = useState(false);
  const [creatingGroup, setCreatingGroup] = useState(false);
  const [createGroupError, setCreateGroupError] = useState("");
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [collapsedAgents, toggleCollapseAgent] = useCollapsedSet("kojo:collapsed-agents");
  const [collapsedAgentThreads, toggleCollapseAgentThreads] = useCollapsedSet("kojo:collapsed-agent-threads");
  const [collapsedGroupDMs, toggleCollapseGroupDM] = useCollapsedSet("kojo:collapsed-groupdms");
  const navigate = useNavigate();
  const { state: pushState, loading: pushLoading, subscribe: pushSubscribe } = usePushNotifications();
  const createGroupDialogRef = useRef<HTMLDivElement>(null);
  // peerCacheRef holds the last successful session list per peer.
  // Lives outside the loadSessions effect so deleteGroup can evict
  // entries it just removed — otherwise a delete would visibly
  // "undo" itself on the next poll, repainting the row from cache
  // until the owning peer responds again.
  const peerCacheRef = useRef<Map<string, { rows: SessionInfo[]; updatedAt: number }>>(new Map());
  // tombstonesRef gates deleted session keys against in-flight
  // peer list calls. deleteGroup runs `api.sessions.delete` on the
  // peer, but a concurrent loadSessions tick may have already
  // dispatched the GET against the same peer and will return rows
  // that still contain the about-to-be-deleted session. Without a
  // tombstone the stale rows would land in peerCache and the
  // deleted row would reappear until the next successful poll.
  // Entries expire after tombstoneTTL (>= proxy timeout) so the
  // map can't grow unbounded.
  const tombstonesRef = useRef<Map<string, number>>(new Map());
  // Suppress a dismissed transfer-warning generation from an agent-list
  // request that started before the acknowledgement completed. A different
  // generation is never masked, so the next lossy transfer still surfaces.
  const dismissedTransferSkipsRef = useRef<Map<string, string>>(new Map());

  useEffect(() => {
    // loadSessions concurrently queries every non-self peer in
    // addition to the local Hub. A session created on peer X with
    // NewSession's peer selector lives in X's manager; Dashboard
    // would otherwise look empty until the user navigated directly.
    // Stamp `peer` on the wire response so subsequent REST + WS
    // calls (delete, restart, terminal, ws) route through the
    // Hub→peer proxy. Failures per peer are swallowed so one
    // unreachable host can't blank the whole list.
    //
    // In-flight guard: peer-routed list calls inherit the 30s
    // proxy timeout. Without the guard a 3s poll would stack up
    // overlapping outbound requests against a slow / offline peer
    // and eventually exhaust the browser's per-host connection
    // pool. The flag skips ticks while one is still resolving;
    // the next interval just runs again.
    //
    // Stale-while-error: per-peer cache (peerCacheRef) keeps the
    // last successful response for each peer. A rejected fetch
    // (offline peer hitting the proxy timeout) leaves the previous
    // entry in place so its sessions stay visible instead of
    // blanking. We repaint at the top of every tick with
    // (local + cached remote) so a single slow peer can't freeze
    // local-row updates for 30s behind the allSettled barrier.
    //
    // Expiry: cached entries older than peerCacheTTL are dropped.
    // Without this, a peer that was unpaired on the other side
    // (or had its session genuinely deleted while we were unable
    // to reach it) would haunt the dashboard with ghost rows
    // forever — the rejected fetches would keep them pinned. The
    // TTL bounds that staleness to one window.
    const peerCacheTTL = 60_000;
    let inflight = false;
    let cancelled = false;
    // Abort in-flight list calls on unmount. A peer-routed call to an
    // unreachable peer can sit pending for the proxy's timeout; without
    // the abort every remount (e.g. browser back/forward through a
    // thread) leaks another held connection until the browser's
    // per-host pool starves and unrelated fetches hang.
    const abort = new AbortController();
    const peerCache = peerCacheRef.current;
    const tombstones = tombstonesRef.current;

    const sweepTombstones = () => {
      const now = Date.now();
      for (const [k, exp] of [...tombstones.entries()]) {
        if (exp <= now) tombstones.delete(k);
      }
    };

    const mergeAll = (local: SessionInfo[]) => {
      // Dedup by (peer, id) so a Hub-self entry can't collide
      // with a peer-side entry that happens to share an id.
      sweepTombstones();
      const m = new Map<string, SessionInfo>();
      const keep = (s: SessionInfo) => {
        const k = `${s.peer ?? ""}::${s.id}`;
        if (tombstones.has(k)) return;
        m.set(k, s);
      };
      for (const s of local) keep(s);
      const now = Date.now();
      for (const [k, entry] of [...peerCache.entries()]) {
        if (now - entry.updatedAt > peerCacheTTL) {
          peerCache.delete(k);
          continue;
        }
        for (const s of entry.rows) keep(s);
      }
      return Array.from(m.values());
    };

    const loadSessions = async () => {
      if (inflight) return;
      inflight = true;
      try {
        const local = await api.sessions.list(undefined, abort.signal);
        if (cancelled) return;
        // Paint local + last-known remote up front. This is the
        // line that keeps the dashboard responsive when a peer is
        // offline: without it, every tick would block on the
        // proxy timeout below before any setState fired, even
        // though local rows are already in hand.
        setSessions(mergeAll(local));

        let peers: PeerInfo[] = [];
        try {
          peers = (await peersApi.list()).items ?? [];
        } catch {
          // peer registry unavailable: keep local + last cache
          return;
        }
        if (cancelled) return;
        // Don't pre-filter by p.status: a peer marked "offline"
        // in the hub registry might still answer (heartbeat lag,
        // or it just came back). allSettled below absorbs peers
        // that are truly unreachable, so one offline peer never
        // blanks the whole dashboard.
        const remotes = peers.filter((p) => !p.isSelf);
        // Evict cache for peers that vanished from the registry
        // BEFORE awaiting the per-peer list calls. Otherwise an
        // unregister stays masked behind the slowest peer's
        // 30s proxy timeout — the registry already says the peer
        // is gone, so its rows are stale immediately.
        const live = new Set(remotes.map((p) => p.deviceId));
        let evicted = false;
        for (const k of [...peerCache.keys()]) {
          if (!live.has(k)) {
            peerCache.delete(k);
            evicted = true;
          }
        }
        if (evicted) setSessions(mergeAll(local));

        const settled = await Promise.allSettled(
          remotes.map((p) =>
            // Stamp completedAt inside the .then so a fast peer's
            // TTL clock starts when ITS response arrived, not when
            // the slowest peer in this batch finally settled.
            // Otherwise a 60s stale-while-error window can stretch
            // toward 60 + slowestTimeout for the fast peer.
            api.sessions.list(p.deviceId, abort.signal).then((rows) => ({
              rows: rows.map((r) => ({ ...r, peer: r.peer || p.deviceId })),
              completedAt: Date.now(),
            })),
          ),
        );
        if (cancelled) return;
        // Per-peer cache update: fulfilled overwrites, rejected
        // keeps the previous entry (stale-while-error). Filter
        // through tombstones so a row deleted while this fetch
        // was in flight doesn't reappear from a peer that
        // hadn't yet observed the delete.
        remotes.forEach((p, i) => {
          const r = settled[i];
          if (r.status !== "fulfilled") return;
          const filtered = r.value.rows.filter(
            (s) => !tombstones.has(`${s.peer ?? ""}::${s.id}`),
          );
          peerCache.set(p.deviceId, { rows: filtered, updatedAt: r.value.completedAt });
        });
        setSessions(mergeAll(local));
      } catch (err) {
        if (!cancelled) console.error(err);
      } finally {
        inflight = false;
      }
    };
    void loadSessions();
    const interval = setInterval(() => void loadSessions(), 3000);
    return () => {
      cancelled = true;
      abort.abort();
      clearInterval(interval);
    };
  }, []);

  useEffect(() => {
    const loadAgents = () => agentApi.list().then((rows) => {
      setAgents(rows.map((a) =>
        a.lastTransferSkipsGeneration &&
        dismissedTransferSkipsRef.current.get(a.id) === a.lastTransferSkipsGeneration
          ? { ...a, lastTransferSkips: undefined, lastTransferSkipsGeneration: undefined }
          : a,
      ));
    }).catch(console.error);
    loadAgents();
    const interval = setInterval(loadAgents, 5000);
    return () => clearInterval(interval);
  }, []);

  useEffect(() => {
    // Unread counts piggyback on the existing 5s room-list poll (no extra
    // timer). Per-room GET /unread?after=<localStorage lastRead>; failures
    // for one room keep its previous badge.
    //
    // The list and the unread fan-out have separate in-flight guards: the
    // list also carries each thread's busy dot, so one stuck /unread request
    // must not freeze it.
    let cancelled = false;
    let listInflight = false;
    let unreadInflight = false;
    const loadGroups = async () => {
      if (listInflight) return;
      listInflight = true;
      let groups: GroupDMInfo[];
      try {
        groups = await groupdmApi.list();
        if (cancelled) return;
        setGroupDMs(groups);
      } catch (err) {
        if (!cancelled) console.error(err);
        return;
      } finally {
        listInflight = false;
      }
      if (unreadInflight) return;
      unreadInflight = true;
      try {
        const settled = await Promise.allSettled(
          groups.map((g) =>
            groupdmApi.unread(g.id, getLastRead(g.id)).then((u) => [g.id, u] as const),
          ),
        );
        if (cancelled) return;
        setUnreadByRoom((prev) => {
          const next = new Map(prev);
          const live = new Set(groups.map((g) => g.id));
          for (const k of [...next.keys()]) if (!live.has(k)) next.delete(k);
          for (const r of settled) {
            if (r.status === "fulfilled") next.set(r.value[0], r.value[1]);
          }
          return next;
        });
      } finally {
        unreadInflight = false;
      }
    };
    void loadGroups();
    const interval = setInterval(() => void loadGroups(), 5000);
    return () => {
      cancelled = true;
      clearInterval(interval);
    };
  }, []);

  useEffect(() => {
    let cancelled = false;
    let listInflight = false;
    let unreadInflight = false;
    const loadThreads = async () => {
      if (listInflight) return;
      listInflight = true;
      let threads: ThreadInfo[];
      try {
        threads = await threadApi.list();
        if (cancelled) return;
        setThreads(threads);
      } catch (err) {
        if (!cancelled) console.error(err);
        return;
      } finally {
        listInflight = false;
      }
      if (unreadInflight) return;
      unreadInflight = true;
      try {
        const settled = await Promise.allSettled(
          threads.map((th) =>
            threadApi.unread(th.id, getThreadLastRead(th.id)).then((u) => [th.id, u] as const),
          ),
        );
        if (cancelled) return;
        setUnreadByThread((prev) => {
          const next = new Map(prev);
          const live = new Set(threads.map((th) => th.id));
          for (const k of [...next.keys()]) if (!live.has(k)) next.delete(k);
          for (const r of settled) {
            if (r.status === "fulfilled") next.set(r.value[0], r.value[1]);
          }
          return next;
        });
      } finally {
        unreadInflight = false;
      }
    };
    void loadThreads();
    const interval = setInterval(() => void loadThreads(), 5000);
    return () => {
      cancelled = true;
      clearInterval(interval);
    };
  }, []);

  const openNewThread = (agentId: string, e: React.MouseEvent) => {
    e.stopPropagation();
    // Lazy creation: navigate to a draft thread. The thread is only created
    // (POST /api/v1/threads) when the first message is actually sent, so a
    // mis-click leaves no empty thread behind.
    navigate(`/threads/new?agent=${encodeURIComponent(agentId)}`);
  };

  useEffect(() => {
    if (showCreateGroupDialog) createGroupDialogRef.current?.focus();
  }, [showCreateGroupDialog]);

  // External agents are offered in the create dialog as a separate section.
  // Fetched on open (not on mount) so the dashboard pays nothing for a
  // feature most installs never use; failures just hide the section.
  const [externalAgents, setExternalAgents] = useState<ExternalAgent[]>([]);
  useEffect(() => {
    if (!showCreateGroupDialog) return;
    externalAgentApi
      .list()
      .then((r) => setExternalAgents(r.agents.filter((a) => a.enabled)))
      .catch(() => setExternalAgents([]));
  }, [showCreateGroupDialog]);

  useEffect(() => {
    const loadPaused = () => agentApi.cronPaused().then(setCronPaused).catch(console.error);
    loadPaused();
    const interval = setInterval(loadPaused, 5000);
    return () => clearInterval(interval);
  }, []);

  // Rooms show their members' names, so one hidden member hides the room.
  const safety = useSafety();
  const isListed = (agentId: string) => !safety.enabled || safety.allowedAgentIds.includes(agentId);
  const agents = allAgents.filter((a) => isListed(a.id));
  const groupDMs = allGroupDMs.filter((g) => g.members.every((m) => isListed(m.agentId)));
  const listedExternalAgents = externalAgents.filter((a) => isListed(a.id));

  const groups = groupSessions(sessions);
  const groupRooms = [...groupDMs].sort((a, b) => {
    const diff = new Date(b.updatedAt).getTime() - new Date(a.updatedAt).getTime();
    if (diff !== 0 && !Number.isNaN(diff)) return diff;
    return a.id.localeCompare(b.id);
  });
  // Group threads under their owning agent, sorted most-recently-active first.
  const threadsByAgent = new Map<string, ThreadInfo[]>();
  for (const th of allThreads) {
    if (!isListed(th.agentId)) continue;
    let list = threadsByAgent.get(th.agentId);
    if (!list) {
      list = [];
      threadsByAgent.set(th.agentId, list);
    }
    list.push(th);
  }
  for (const list of threadsByAgent.values()) {
    list.sort((a, b) => {
      const diff = new Date(b.updatedAt).getTime() - new Date(a.updatedAt).getTime();
      if (diff !== 0 && !Number.isNaN(diff)) return diff;
      return a.id.localeCompare(b.id);
    });
  }

  const unreadBadge = (roomId: string) => {
    const u = unreadByRoom.get(roomId);
    if (!u || (u.count <= 0 && !u.mentionsUser)) return null;
    return (
      <span className="ml-1 flex shrink-0 items-center gap-1">
        {u.mentionsUser && (
          <span
            className="flex h-[18px] min-w-[18px] items-center justify-center rounded-full bg-copper px-1 font-mono text-[10px] font-bold text-app"
            title={t("dash.mentionsYou")}
            aria-label={t("dash.mentionsYou")}
          >
            @
          </span>
        )}
        {u.count > 0 && (
          <span
            className="flex h-[18px] min-w-[18px] items-center justify-center rounded-full bg-lamp-run/80 px-1.5 font-mono text-[10px] font-bold text-app"
            title={t("dash.unread", { count: `${u.count}${u.hasMore ? "+" : ""}` })}
            aria-label={t("dash.unread", { count: `${u.count}${u.hasMore ? "+" : ""}` })}
          >
            {u.count}
            {u.hasMore ? "+" : ""}
          </span>
        )}
      </span>
    );
  };

  const roomRow = (g: GroupDMInfo) => {
    const open = !collapsedGroupDMs.has(g.id);
    return (
      <div key={g.id} className={`flex items-stretch transition-colors hover:bg-hover${rowEdge(g.id === activeGroupId)}`}>
        <button
          onClick={() => navigate(`/groupdms/${g.id}`)}
          className={`flex min-w-0 flex-1 items-center gap-3 ${open ? "py-3" : "py-2"} pl-3 pr-1 text-left`}
        >
          {open && (
            <div className="flex shrink-0 -space-x-1.5">
              {g.members.slice(0, 3).map((m) => (
                <AgentAvatar key={m.agentId} agentId={m.agentId} name={m.agentName} size="xs" />
              ))}
            </div>
          )}
          <div className="min-w-0 flex-1">
            <div className="flex items-baseline gap-2">
              <span className="min-w-0 truncate text-[15px] font-semibold text-ink">{g.name}</span>
              {unreadBadge(g.id)}
              {open && <RelTime value={g.updatedAt} className="ml-auto" />}
            </div>
            {open && (
              <div className="mt-0.5 truncate text-[13px] text-ink-dim">
                {g.members.map((m) => m.agentName).join(", ")}
              </div>
            )}
          </div>
        </button>

        <button
          onClick={(e) => toggleCollapseGroupDM(g.id, e)}
          className="flex w-8 shrink-0 items-center justify-center text-ink-faint transition-colors hover:text-ink-dim"
          title={open ? t("dash.collapse") : t("dash.expand")}
          aria-label={open ? t("dash.collapse") : t("dash.expand")}
        >
          <svg
            className={`h-3 w-3 transition-transform ${open ? "rotate-90" : ""}`}
            fill="none"
            viewBox="0 0 24 24"
            stroke="currentColor"
            strokeWidth={2}
          >
            <path strokeLinecap="round" strokeLinejoin="round" d="M9 5l7 7-7 7" />
          </svg>
        </button>
      </div>
    );
  };
  const hasAnySessions = sessions.some((s) => !s.internal);
  const visibleSessions = sessions.filter((s) => !s.internal);
  // "Running" = live terminal sessions plus agents with an in-flight chat.
  // The session counter alone stayed at 0 while agents chatted (no terminal
  // session is spawned for a chat turn), so fold in the server-side busy flag.
  const busyAgentCount = agents.filter((a) => a.busy).length;
  const runningCount =
    visibleSessions.filter((s) => s.status === "running").length + busyAgentCount;
  // Rank agents waiting on a human answer above busy agents above everyone
  // else, so a turn blocked on AskUserQuestion (and, one tier down, any
  // in-flight chat) floats to the top regardless of recency. Lower rank
  // sorts first.
  // agentErrored: the agent's most recent transcript entry is a turn-failure
  // marker and no new turn is in flight. Busy suppresses it — a retry is
  // already running, so the stale error would just be noise.
  const agentErrored = (a: AgentInfo) =>
    !a.busy && !a.awaitingAnswer && !a.holderPeer && isTurnErrorPreview(a.lastMessage);
  // attention ranks just under awaitingAnswer: both are "the agent wants
  // you", but a blocked turn is strictly more urgent than a page that
  // lets the turn keep running.
  const agentRank = (a: AgentInfo) => {
    if (a.awaitingAnswer) return 0;
    if (a.attention) return 1;
    if (a.busy) return 2;
    if (agentErrored(a)) return 3;
    return 4;
  };
  // Order by most-recent activity: newest last message first. lastMessageAt
  // is epoch-millis (server-derived from the message row's created_at), so
  // it survives restarts and doesn't suffer the same-second ties that the
  // seconds-resolution updatedAt string produced — Manager.List() iterates a
  // map (random input order per request), so a tie group would otherwise
  // reshuffle on every reload. Agents with no messages (lastMessageAt 0/
  // undefined) sort last, ordered by createdAt desc; id is the final
  // deterministic tiebreak.
  const sortedAgents = [...agents].sort((a, b) => {
    const rdiff = agentRank(a) - agentRank(b);
    if (rdiff !== 0) return rdiff;
    const aTs = a.lastMessageAt ?? 0;
    const bTs = b.lastMessageAt ?? 0;
    if (aTs !== bTs) return bTs - aTs;
    // Both without messages (or the extraordinarily unlikely exact-millis
    // tie): fall back to creation time, newest first.
    const cdiff = new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime();
    if (cdiff !== 0 && !Number.isNaN(cdiff)) return cdiff;
    return a.id.localeCompare(b.id);
  });
  const selectedNewGroupMembers = [
    ...sortedAgents.filter((a) => newGroupMemberIds.has(a.id)),
    ...listedExternalAgents.filter((a) => newGroupMemberIds.has(a.id)),
  ];

  const resetCreateGroupForm = () => {
    setNewGroupName("");
    setNewGroupMemberIds(new Set());
    setNewGroupNotifyMembers(false);
    setCreateGroupError("");
  };

  const toggleNewGroupMember = (agentId: string) => {
    setNewGroupMemberIds((prev) => {
      const next = new Set(prev);
      if (next.has(agentId)) next.delete(agentId);
      else next.add(agentId);
      return next;
    });
  };

  const submitCreateGroup = async (e: React.FormEvent) => {
    e.preventDefault();
    const memberIds = [...newGroupMemberIds];
    if (memberIds.length < 2) {
      setCreateGroupError(t("dash.selectMin2"));
      return;
    }
    setCreatingGroup(true);
    setCreateGroupError("");
    try {
      const created = await groupdmApi.create(newGroupName.trim(), memberIds, {
        notifyMembers: newGroupNotifyMembers,
      });
      setGroupDMs((prev) => [created, ...prev.filter((g) => g.id !== created.id)]);
      resetCreateGroupForm();
      setShowCreateGroupDialog(false);
      navigate(`/groupdms/${created.id}`);
    } catch (err) {
      setCreateGroupError(err instanceof Error ? err.message : t("dash.createGroupFailed"));
    } finally {
      setCreatingGroup(false);
    }
  };

  const toggleExpand = (key: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  // sessionHref preserves the session's home peer so a click on a
  // peer-routed entry lands on the right host. Empty peer → local.
  const sessionHref = (s: SessionInfo) =>
    s.peer ? `/session/${s.id}?peer=${encodeURIComponent(s.peer)}` : `/session/${s.id}`;

  const deleteGroup = async (g: SessionGroup, e: React.MouseEvent) => {
    e.stopPropagation();
    const all = [g.primary, ...g.others];
    const results = await Promise.allSettled(all.map((s) => api.sessions.delete(s.id, s.peer)));
    const deletedKeys = new Set<string>();
    results.forEach((r, i) => {
      if (r.status === "fulfilled") deletedKeys.add(`${all[i].peer ?? ""}::${all[i].id}`);
    });
    if (deletedKeys.size > 0) {
      setSessions((prev) => prev.filter((s) => !deletedKeys.has(`${s.peer ?? ""}::${s.id}`)));
      // Evict deleted rows from the per-peer cache too. Without
      // this, the next loadSessions tick would repaint the row
      // from cache (because the owning peer might still be on its
      // proxy timeout) and the deletion would visibly flicker
      // back in until the peer responds again.
      for (const [k, entry] of peerCacheRef.current.entries()) {
        const next = entry.rows.filter((s) => !deletedKeys.has(`${s.peer ?? ""}::${s.id}`));
        if (next.length !== entry.rows.length) {
          peerCacheRef.current.set(k, { rows: next, updatedAt: entry.updatedAt });
        }
      }
      // Tombstone the keys for one proxy-timeout window. A
      // loadSessions tick that dispatched its peer GET before
      // this delete landed will still return the row; without
      // a tombstone it would re-enter peerCache and repaint
      // until the next successful poll observed the delete.
      const expiry = Date.now() + 60_000;
      for (const k of deletedKeys) tombstonesRef.current.set(k, expiry);
    }
  };

  return (
    <div className="min-h-full bg-app text-ink">
      <Header />

      <div className={`mx-auto max-w-[720px] px-4${sidebar ? " lg:max-w-none lg:px-3" : ""}`}>
        {/* Fleet summary strip */}
        <div className="flex items-center gap-1.5 pt-3 font-mono text-[12px] text-ink-dim">
          <Lamp state="run" pulse={runningCount > 0} size={7} />
          <span className="truncate">
            {t("dash.fleetSummary", {
              running: runningCount,
              agents: sortedAgents.length,
              sessions: visibleSessions.length,
            })}
            {groupDMs.length > 0 ? t("dash.fleetDms", { count: groupDMs.length }) : ""}
          </span>
        </div>

        {pushState === "default" && (
          <div className="mt-3 flex items-center gap-3 rounded-[10px] border border-hairline bg-surface px-3 py-2">
            <span className="flex-1 text-[13px] text-ink-dim">
              {t("dash.enableNotifPrompt")}
            </span>
            <button
              onClick={pushSubscribe}
              disabled={pushLoading}
              className="whitespace-nowrap text-[13px] font-medium text-copper transition-colors hover:text-copper-bright disabled:opacity-40"
            >
              {pushLoading ? "..." : t("dash.enable")}
            </button>
          </div>
        )}

        <main className="space-y-6 py-4">
        {/* Agents Section */}
        <section>
          <div className="mb-2 flex items-center justify-between px-0.5">
            <h2 className="font-mono text-[11px] uppercase tracking-wide text-ink-faint">
              {t("dash.agents")} · {sortedAgents.length}
            </h2>
            {agents.some((a) => (a.cronExpr ?? "") !== "") && (
              <button
                onClick={() => {
                  const next = !cronPaused;
                  setCronPaused(next);
                  agentApi.setCronPaused(next).catch(() => setCronPaused(!next));
                }}
                className="flex items-center gap-1.5"
              >
                <span className={`relative inline-flex h-3 w-6 shrink-0 items-center rounded-full transition-colors duration-200 ${
                  cronPaused ? "bg-hairline" : "bg-lamp-run/50"
                }`}>
                  <span className={`inline-block h-2 w-2 rounded-full bg-ink transition-transform duration-200 ${
                    cronPaused ? "translate-x-0.5" : "translate-x-[14px]"
                  }`} />
                </span>
                <span className="font-mono text-[10px] text-ink-faint">
                  {cronPaused ? t("dash.cronPaused") : t("dash.cronRunning")}
                </span>
              </button>
            )}
          </div>

          {sortedAgents.length === 0 ? (
            <p className="py-8 text-center text-sm text-ink-faint">{t("dash.noAgents")}</p>
          ) : (
            <div className="divide-y divide-hairline overflow-hidden rounded-[10px] border border-hairline bg-surface">
              {sortedAgents.map((agent) => {
                const open = !collapsedAgents.has(agent.id);
                const agentThreads = threadsByAgent.get(agent.id) ?? [];
                const threadsCollapsed = collapsedAgentThreads.has(agent.id);
                const anyThreadBusy = agentThreads.some((th) => th.busy);
                const totalThreadUnread = agentThreads.reduce(
                  (sum, th) => sum + (unreadByThread.get(th.id)?.count ?? 0),
                  0,
                );
                const errored = agentErrored(agent);
                const ts = agent.lastMessage ? agent.lastMessage.timestamp : agent.createdAt;
                const preview = agent.holderPeer
                  ? t("dash.transferringPreview", {
                      peer: agent.holderPeerName || agent.holderPeer.slice(0, 8),
                    })
                  : agent.lastMessage
                    ? `${agent.lastMessage.role === "user" ? t("dash.youPrefix") : ""}${agent.lastMessage.content}`
                    : agent.persona
                      ? agent.persona.slice(0, 60) + (agent.persona.length > 60 ? "..." : "")
                      : t("dash.noMessagesYet");
                return (
                  <div key={agent.id}>
                    <div
                      className={`flex items-stretch transition-colors hover:bg-hover${rowEdge(agent.id === activeAgentId)}${
                        agent.awaitingAnswer
                          ? " bg-lamp-warn/10"
                          : agent.attention
                            ? " bg-copper/10"
                            : errored
                              ? " bg-lamp-err/10"
                              : ""
                      }`}
                    >
                    <div className="flex min-w-0 flex-1 flex-col">
                      <button
                        onClick={() => navigate(`/agents/${agent.id}`)}
                        className={`flex min-w-0 items-center gap-3 ${open ? "py-3" : "py-2"} pl-3 pr-1 text-left`}
                      >
                        {open && (
                          <AgentAvatar agentId={agent.id} name={agent.name} size="xs" cacheBust={agent.avatarHash} />
                        )}
                        <div className="min-w-0 flex-1">
                          <div className="flex items-baseline gap-2">
                            <span className="min-w-0 truncate text-[15px] font-semibold text-ink">{agent.name}</span>
                            {agent.busy && !agent.awaitingAnswer && (
                              <span
                                className="h-2 w-2 shrink-0 animate-lamp-pulse rounded-full bg-copper"
                                title={t("dash.processing")}
                                aria-label={t("dash.processing")}
                              />
                            )}
                            {agent.awaitingAnswer && (
                              <span className="flex shrink-0 items-center gap-1 rounded-full bg-lamp-warn/15 px-1.5 py-0.5 text-[10px] font-semibold text-lamp-warn">
                                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-lamp-warn" />
                                {t("dash.awaitingAnswer")}
                              </span>
                            )}
                            {agent.attention && !agent.awaitingAnswer && (
                              <span
                                className="flex shrink-0 items-center gap-1 rounded-full bg-copper/15 px-1.5 py-0.5 text-[10px] font-semibold text-copper"
                                title={agent.attentionReason || t("dash.attention")}
                              >
                                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-copper" />
                                <span>{t("dash.attention")}</span>
                                {agent.attentionCount && agent.attentionCount > 1 && (
                                  <span
                                    className="rounded-full bg-copper/20 px-1 text-[9px] tabular-nums"
                                    aria-label={t("chat.attentionCount", { count: agent.attentionCount })}
                                  >
                                    {agent.attentionCount}
                                  </span>
                                )}
                              </span>
                            )}
                            {errored && (
                              <span className="flex shrink-0 items-center gap-1 rounded-full bg-lamp-err/15 px-1.5 py-0.5 text-[10px] font-semibold text-lamp-err">
                                <span className="h-1.5 w-1.5 rounded-full bg-lamp-err" />
                                {t("dash.turnError")}
                              </span>
                            )}
                            {agent.holderPeer && (
                              <span className="shrink-0 text-[10px] text-copper" title={agent.holderPeer}>
                                {t("dash.transferring", {
                                  peer: agent.holderPeerName || agent.holderPeer.slice(0, 8),
                                })}
                              </span>
                            )}
                            {open && <RelTime value={ts} className="ml-auto" />}
                          </div>
                          {agent.attention && agent.attentionReason && (
                            <div className="mt-0.5 line-clamp-3 break-words text-[13px] text-copper" title={agent.attentionReason}>
                              {agent.attentionReason}
                            </div>
                          )}
                          {open && (
                            <>
                              <div className={`mt-0.5 truncate text-[13px] ${errored ? "text-lamp-err/90" : "text-ink-dim"}`}>{preview}</div>
                              <div className="mt-1 flex min-w-0 items-center gap-1.5 overflow-hidden">
                                <Chip className="shrink-0">{agent.tool}</Chip>
                                {agent.model && <Chip className="min-w-0 max-w-[45%]" title={agent.model}>{agent.model}</Chip>}
                                {supportsEffort(agent.tool) && (
                                  <Chip
                                    className="shrink-0"
                                    title={t("dash.configuredEffort", { level: agent.effort || t("field.effortCliDefault") })}
                                  >
                                    {agent.effort || t("dash.effortDefault")}
                                  </Chip>
                                )}
                                {agent.workDir && (
                                  <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-ink-faint">{agent.workDir}</span>
                                )}
                              </div>
                            </>
                          )}
                        </div>
                      </button>
                      {open && agent.lastTransferSkipsGeneration && (
                        <div className="px-3 pb-2">
                          <TransferSkipsNotice
                            key={agent.lastTransferSkipsGeneration}
                            skips={agent.lastTransferSkips}
                            onDismiss={async () => {
                              const generation = agent.lastTransferSkipsGeneration!;
                              await agentApi.dismissTransferSkips(agent.id, generation);
                              dismissedTransferSkipsRef.current.set(agent.id, generation);
                              setAgents((prev) => prev.map((a) =>
                                a.id === agent.id && a.lastTransferSkipsGeneration === generation
                                  ? {
                                      ...a,
                                      lastTransferSkips: undefined,
                                      lastTransferSkipsGeneration: undefined,
                                    }
                                  : a,
                              ));
                            }}
                          />
                        </div>
                      )}
                    </div>

                    {agent.holderPeer && (
                      <button
                        onClick={async (e) => {
                          e.stopPropagation();
                          if (!window.confirm(t("dash.forceReclaimConfirm", {
                            name: agent.name,
                            holder: agent.holderPeerName || (agent.holderPeer ?? "").slice(0, 8),
                          }))) return;
                          try {
                            await agentApi.forceReclaim(agent.id);
                            // List poll picks the new state up on the
                            // next 5s tick; force a refresh for snappy UX.
                            const fresh = await agentApi.list();
                            setAgents(fresh);
                          } catch (err) {
                            console.error("force-reclaim failed", err);
                            window.alert(t("dash.forceReclaimFailed", { err: errMsg(err) }));
                          }
                        }}
                        className="my-2 mr-1 shrink-0 self-start rounded-full border border-lamp-warn/40 px-2 py-1 text-[10px] text-lamp-warn transition-colors hover:bg-lamp-warn/10"
                        title={t("dash.forceReclaimTitle")}
                      >
                        {t("dash.forceReclaim")}
                      </button>
                    )}

                    {agentThreads.length > 0 && (
                      <button
                        type="button"
                        onClick={(e) => toggleCollapseAgentThreads(agent.id, e)}
                        className="my-auto flex h-7 shrink-0 items-center gap-1 rounded-full px-1.5 font-mono text-[11px] text-ink-faint transition-colors hover:bg-hover hover:text-ink"
                        title={
                          threadsCollapsed
                            ? t("dash.expandThreads", { name: agent.name, count: agentThreads.length })
                            : t("dash.collapseThreads", { name: agent.name, count: agentThreads.length })
                        }
                        aria-label={
                          threadsCollapsed
                            ? t("dash.expandThreads", { name: agent.name, count: agentThreads.length })
                            : t("dash.collapseThreads", { name: agent.name, count: agentThreads.length })
                        }
                        aria-expanded={!threadsCollapsed}
                      >
                        <svg
                          className={`h-2.5 w-2.5 transition-transform ${threadsCollapsed ? "" : "rotate-90"}`}
                          fill="none"
                          viewBox="0 0 24 24"
                          stroke="currentColor"
                          strokeWidth={2.5}
                        >
                          <path strokeLinecap="round" strokeLinejoin="round" d="M9 5l7 7-7 7" />
                        </svg>
                        <span>{agentThreads.length}</span>
                        {threadsCollapsed && anyThreadBusy && (
                          <span
                            className="h-1.5 w-1.5 shrink-0 animate-lamp-pulse rounded-full bg-copper"
                            title={t("dash.processing")}
                          />
                        )}
                        {threadsCollapsed && totalThreadUnread > 0 && (
                          <span className="flex h-[15px] min-w-[15px] items-center justify-center rounded-full bg-lamp-run/80 px-1 text-[9px] font-bold text-app">
                            {totalThreadUnread}
                          </span>
                        )}
                      </button>
                    )}

                    <button
                      onClick={(e) => openNewThread(agent.id, e)}
                      className="flex w-8 shrink-0 items-center justify-center text-ink-faint transition-colors hover:text-copper disabled:opacity-40"
                      title={t("dash.newThread")}
                      aria-label={t("dash.newThreadWith", { name: agent.name })}
                    >
                      {/* MessageSquarePlus: a chat bubble with a "+", conveying
                          "start a new thread/conversation". */}
                        <svg
                          viewBox="0 0 24 24"
                          fill="none"
                          stroke="currentColor"
                          strokeWidth="2"
                          strokeLinecap="round"
                          strokeLinejoin="round"
                          className="h-4 w-4"
                        >
                          <path d="M21 11.5a8.38 8.38 0 0 1-.9 3.8 8.5 8.5 0 0 1-7.6 4.7 8.38 8.38 0 0 1-3.8-.9L3 21l1.9-5.7a8.38 8.38 0 0 1-.9-3.8 8.5 8.5 0 0 1 4.7-7.6 8.38 8.38 0 0 1 3.8-.9h.5a8.48 8.48 0 0 1 8 8v.5z" />
                          <line x1="12" y1="8" x2="12" y2="14" />
                          <line x1="9" y1="11" x2="15" y2="11" />
                        </svg>
                    </button>

                    <button
                      onClick={(e) => toggleCollapseAgent(agent.id, e)}
                      className="flex w-8 shrink-0 items-center justify-center text-ink-faint transition-colors hover:text-ink-dim"
                      title={open ? t("dash.collapse") : t("dash.expand")}
                      aria-label={open ? t("dash.collapse") : t("dash.expand")}
                    >
                      <svg
                        className={`h-3 w-3 transition-transform ${open ? "rotate-90" : ""}`}
                        fill="none"
                        viewBox="0 0 24 24"
                        stroke="currentColor"
                        strokeWidth={2}
                      >
                        <path strokeLinecap="round" strokeLinejoin="round" d="M9 5l7 7-7 7" />
                      </svg>
                    </button>
                    </div>
                    {agentThreads.length > 0 && !threadsCollapsed && (
                      <div className="border-t border-hairline/60 bg-app/30">
                        <div className="ml-5 divide-y divide-hairline/40 border-l border-hairline/80">
                          {agentThreads.map((th) => {
                            const thActive = th.id === activeThreadId;
                            const thUnread = unreadByThread.get(th.id);
                            return (
                              <button
                                key={th.id}
                                type="button"
                                onClick={() => navigate(`/threads/${th.id}`)}
                                className={`flex w-full min-w-0 items-center gap-2 py-1.5 pl-3 pr-3 text-left transition-colors hover:bg-hover${rowEdge(thActive)}`}
                              >
                                <span
                                  className={`min-w-0 flex-1 truncate text-[13px] ${
                                    thActive ? "font-medium text-ink" : "text-ink-dim"
                                  }`}
                                >
                                  {th.name}
                                </span>
                                {th.busy && (
                                  <span
                                    className="h-1.5 w-1.5 shrink-0 animate-lamp-pulse rounded-full bg-copper"
                                    title={t("dash.processing")}
                                    aria-label={t("dash.processing")}
                                  />
                                )}
                                {thUnread && thUnread.count > 0 && (
                                  <span
                                    className="flex h-[16px] min-w-[16px] shrink-0 items-center justify-center rounded-full bg-lamp-run/80 px-1 font-mono text-[10px] font-bold text-app"
                                    title={t("dash.unread", {
                                      count: `${thUnread.count}${thUnread.hasMore ? "+" : ""}`,
                                    })}
                                    aria-label={t("dash.unread", {
                                      count: `${thUnread.count}${thUnread.hasMore ? "+" : ""}`,
                                    })}
                                  >
                                    {thUnread.count}
                                    {thUnread.hasMore ? "+" : ""}
                                  </span>
                                )}
                                <RelTime value={th.updatedAt} className="shrink-0" />
                              </button>
                            );
                          })}
                        </div>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </section>

        {/* Group DMs Section */}
        <section>
          <div className="mb-2 flex items-center justify-between px-0.5">
            <h2 className="font-mono text-[11px] uppercase tracking-wide text-ink-faint">
              {t("dash.groupDms")} · {groupRooms.length}
            </h2>
            <button
              onClick={() => {
                resetCreateGroupForm();
                setShowCreateGroupDialog(true);
              }}
              disabled={sortedAgents.length < 2}
              className="rounded-full border border-hairline px-2.5 py-1 font-mono text-[11px] text-ink-dim transition-colors hover:bg-hover hover:text-ink disabled:opacity-40"
            >
              {t("dash.plusGroup")}
            </button>
          </div>

          {groupRooms.length === 0 ? (
            <p className="py-8 text-center text-sm text-ink-faint">{t("dash.noGroupDms")}</p>
          ) : (
            <div className="divide-y divide-hairline overflow-hidden rounded-[10px] border border-hairline bg-surface">
              {groupRooms.map(roomRow)}
            </div>
          )}
        </section>

        {/* Sessions Section */}
        <section>
          <div className="mb-2 flex items-center justify-between px-0.5">
            <h2 className="font-mono text-[11px] uppercase tracking-wide text-ink-faint">
              {t("dash.sessions")} · {groups.length}
            </h2>
          </div>

          {!hasAnySessions ? (
            <p className="py-8 text-center text-sm text-ink-faint">{t("dash.noSessions")}</p>
          ) : (
            <div className="divide-y divide-hairline overflow-hidden rounded-[10px] border border-hairline bg-surface">
              {groups.map((g) => {
                const runningOthers = g.others.filter((s) => s.status === "running");
                const stoppedOthers = g.others.filter((s) => s.status !== "running");
                const allExited = g.primary.status !== "running" && runningOthers.length === 0;
                const groupActive =
                  activeSessionId !== null &&
                  [g.primary, ...g.others].some((s) => s.id === activeSessionId);
                return (
                  <div key={g.key}>
                    <div className={`flex items-stretch transition-colors hover:bg-hover${rowEdge(groupActive)}`}>
                      <button
                        onClick={() => navigate(sessionHref(g.primary))}
                        className="flex min-w-0 flex-1 items-center gap-2.5 px-3 py-3 text-left"
                      >
                        <Lamp
                          state={sessionLampState(g.primary)}
                          pulse={g.primary.status === "running"}
                        />
                        <div className="min-w-0 flex-1">
                          <div className="flex min-w-0 items-center gap-2">
                            <span className="font-mono text-[14px] font-semibold text-ink">{g.tool}</span>
                            {g.primary.toolSessionId && (
                              <span className="truncate font-mono text-[11px] text-ink-faint">
                                {g.primary.toolSessionId.slice(0, 8)}
                              </span>
                            )}
                            {g.primary.exitCode !== undefined && (
                              <span className="shrink-0 font-mono text-[11px] text-ink-faint">
                                {t("dash.exit", { code: g.primary.exitCode })}
                              </span>
                            )}
                          </div>
                          <div className="mt-0.5 truncate font-mono text-[12px] text-ink-dim">{g.workDir}</div>
                        </div>
                      </button>
                      <div className="flex shrink-0 items-center gap-0.5 pr-2">
                        <RelTime value={g.primary.createdAt} className="mr-1" />
                        <button
                          onClick={() => navigate(`/new?tool=${encodeURIComponent(g.tool)}&workDir=${encodeURIComponent(g.workDir)}`)}
                          className="rounded-[10px] p-2 text-ink-faint transition-colors hover:bg-hover hover:text-ink"
                          title={t("dash.newSession")}
                          aria-label={t("dash.newSession")}
                        >
                          <svg viewBox="0 0 20 20" fill="currentColor" className="h-5 w-5">
                            <path d="M10.75 4.75a.75.75 0 00-1.5 0v4.5h-4.5a.75.75 0 000 1.5h4.5v4.5a.75.75 0 001.5 0v-4.5h4.5a.75.75 0 000-1.5h-4.5v-4.5z" />
                          </svg>
                        </button>
                        {allExited && (
                          <button
                            onClick={(e) => deleteGroup(g, e)}
                            className="rounded-[10px] p-2 text-ink-faint transition-colors hover:bg-hover hover:text-lamp-err"
                            title={t("dash.remove")}
                            aria-label={t("dash.remove")}
                          >
                            <svg viewBox="0 0 20 20" fill="currentColor" className="h-5 w-5">
                              <path fillRule="evenodd" d="M8.75 1A2.75 2.75 0 006 3.75v.443c-.795.077-1.584.176-2.365.298a.75.75 0 10.23 1.482l.149-.022.841 10.518A2.75 2.75 0 007.596 19h4.807a2.75 2.75 0 002.742-2.53l.841-10.519.149.023a.75.75 0 00.23-1.482A41.03 41.03 0 0014 4.193V3.75A2.75 2.75 0 0011.25 1h-2.5zM10 4c.84 0 1.673.025 2.5.075V3.75c0-.69-.56-1.25-1.25-1.25h-2.5c-.69 0-1.25.56-1.25 1.25v.325C8.327 4.025 9.16 4 10 4zM8.58 7.72a.75.75 0 00-1.5.06l.3 7.5a.75.75 0 101.5-.06l-.3-7.5zm4.34.06a.75.75 0 10-1.5-.06l-.3 7.5a.75.75 0 101.5.06l.3-7.5z" clipRule="evenodd" />
                            </svg>
                          </button>
                        )}
                      </div>
                    </div>
                    {runningOthers.map((s) => (
                      <button
                        key={s.id}
                        onClick={() => navigate(sessionHref(s))}
                        className="flex w-full items-center gap-2 border-t border-hairline px-3 py-2 text-left font-mono text-[11px] text-ink-faint transition-colors hover:bg-hover"
                      >
                        <Lamp state="run" pulse size={6} />
                        <span>{s.status}</span>
                        {s.toolSessionId && <span>{s.toolSessionId.slice(0, 8)}</span>}
                        <RelTime value={s.createdAt} className="ml-auto" />
                      </button>
                    ))}
                    {stoppedOthers.length > 0 && (
                      <>
                        <button
                          onClick={() => toggleExpand(g.key)}
                          className="w-full border-t border-hairline px-3 py-2 text-left font-mono text-[11px] text-ink-faint transition-colors hover:text-ink-dim"
                        >
                          {expanded.has(g.key) ? t("dash.hide") : t("dash.more", { count: stoppedOthers.length })}
                        </button>
                        {expanded.has(g.key) && stoppedOthers.map((s) => (
                          <button
                            key={s.id}
                            onClick={() => navigate(sessionHref(s))}
                            className="flex w-full items-center gap-2 border-t border-hairline px-3 py-2 text-left font-mono text-[11px] text-ink-faint transition-colors hover:bg-hover"
                          >
                            <Lamp state={sessionLampState(s)} size={6} />
                            <span>{s.status}</span>
                            {s.toolSessionId && <span>{s.toolSessionId.slice(0, 8)}</span>}
                            {s.exitCode !== undefined && <span>{t("dash.exitParen", { code: s.exitCode })}</span>}
                            <RelTime value={s.createdAt} className="ml-auto" />
                          </button>
                        ))}
                      </>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </section>
        </main>
      </div>

      {showCreateGroupDialog && (
        <div
          ref={createGroupDialogRef}
          tabIndex={-1}
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4 outline-none"
          onClick={(e) => {
            if (e.target === e.currentTarget && !creatingGroup) {
              setShowCreateGroupDialog(false);
            }
          }}
          onKeyDown={(e) => {
            if (e.key === "Escape" && !creatingGroup) setShowCreateGroupDialog(false);
          }}
        >
          <form
            onSubmit={submitCreateGroup}
            className="flex max-h-[85vh] w-full max-w-[420px] flex-col rounded-[10px] border border-hairline bg-raised shadow-xl shadow-black/50"
          >
            <div className="flex shrink-0 items-center justify-between border-b border-hairline px-4 py-3">
              <h3 className="text-sm font-medium text-ink">{t("dash.newGroupDm")}</h3>
              <button
                type="button"
                onClick={() => setShowCreateGroupDialog(false)}
                disabled={creatingGroup}
                className="rounded p-1 text-ink-faint transition-colors hover:text-ink disabled:opacity-40"
                aria-label={t("common.close")}
              >
                <svg viewBox="0 0 16 16" fill="currentColor" className="h-4 w-4">
                  <path d="M5.28 4.22a.75.75 0 00-1.06 1.06L6.94 8l-2.72 2.72a.75.75 0 101.06 1.06L8 9.06l2.72 2.72a.75.75 0 101.06-1.06L9.06 8l2.72-2.72a.75.75 0 00-1.06-1.06L8 6.94 5.28 4.22z" />
                </svg>
              </button>
            </div>

            <div className="space-y-4 overflow-y-auto p-4">
              <label className="block">
                <span className="mb-1 block text-xs text-ink-dim">{t("dash.name")}</span>
                <input
                  value={newGroupName}
                  onChange={(e) => setNewGroupName(e.target.value)}
                  placeholder={selectedNewGroupMembers.map((a) => a.name).join(", ")}
                  disabled={creatingGroup}
                  className="w-full rounded-[10px] border border-hairline bg-app px-3 py-2 text-sm text-ink placeholder:text-ink-faint focus:border-copper disabled:opacity-50"
                  autoFocus
                />
              </label>

              <label className="flex cursor-pointer select-none items-center gap-2 text-sm text-ink">
                <input
                  type="checkbox"
                  checked={newGroupNotifyMembers}
                  onChange={(e) => setNewGroupNotifyMembers(e.target.checked)}
                  disabled={creatingGroup}
                  className="rounded border-hairline bg-raised accent-[color:var(--color-copper)]"
                />
                {t("dash.notifyMembers")}
              </label>

              <div>
                <div className="mb-2 flex items-center justify-between">
                  <span className="text-xs text-ink-dim">{t("dash.members")}</span>
                  <span className="text-[10px] text-ink-faint">{t("dash.selected", { count: newGroupMemberIds.size })}</span>
                </div>
                <div className="space-y-1.5">
                  {sortedAgents.map((agent) => {
                    const checked = newGroupMemberIds.has(agent.id);
                    return (
                      <label
                        key={agent.id}
                        className={`flex cursor-pointer select-none items-center gap-3 rounded-[10px] border p-2 transition-colors ${
                          checked
                            ? "border-copper/50 bg-copper/10"
                            : "border-hairline bg-app hover:bg-hover"
                        }`}
                      >
                        <input
                          type="checkbox"
                          checked={checked}
                          onChange={() => toggleNewGroupMember(agent.id)}
                          disabled={creatingGroup}
                          className="rounded border-hairline bg-raised accent-[color:var(--color-copper)]"
                        />
                        <AgentAvatar agentId={agent.id} name={agent.name} size="xs" cacheBust={agent.avatarHash} />
                        <div className="min-w-0 flex-1">
                          <div className="truncate text-sm text-ink">{agent.name}</div>
                          <div className="truncate font-mono text-[10px] text-ink-faint">{agent.tool}</div>
                        </div>
                      </label>
                    );
                  })}
                </div>
                {listedExternalAgents.length > 0 && (
                  <>
                    <div className="mb-2 mt-3 text-xs text-ink-dim">{t("xa.pickerSection")}</div>
                    <div className="space-y-1.5">
                      {listedExternalAgents.map((xa) => {
                        const checked = newGroupMemberIds.has(xa.id);
                        return (
                          <label
                            key={xa.id}
                            className={`flex cursor-pointer select-none items-center gap-3 rounded-[10px] border p-2 transition-colors ${
                              checked
                                ? "border-copper/50 bg-copper/10"
                                : "border-hairline bg-app hover:bg-hover"
                            }`}
                          >
                            <input
                              type="checkbox"
                              checked={checked}
                              onChange={() => toggleNewGroupMember(xa.id)}
                              disabled={creatingGroup}
                              className="rounded border-hairline bg-raised accent-[color:var(--color-copper)]"
                            />
                            <Lamp state={xa.online ? "run" : "off"} />
                            <div className="min-w-0 flex-1">
                              <div className="flex items-center gap-1.5">
                                <span className="truncate text-sm text-ink">{xa.name}</span>
                                <span className="shrink-0 rounded-full border border-hairline px-1.5 font-mono text-[10px] text-ink-faint">
                                  {t("xa.badge")}
                                </span>
                              </div>
                              <div className="truncate text-[10px] text-ink-faint">
                                {xa.description || xa.nodeName || xa.id}
                              </div>
                            </div>
                          </label>
                        );
                      })}
                    </div>
                  </>
                )}
              </div>

              {createGroupError && (
                <p className="text-xs text-lamp-err">{createGroupError}</p>
              )}
            </div>

            <div className="flex shrink-0 justify-end gap-2 border-t border-hairline px-4 py-3">
              <button
                type="button"
                onClick={() => setShowCreateGroupDialog(false)}
                disabled={creatingGroup}
                className="rounded-[10px] px-3 py-1.5 text-sm text-ink-dim transition-colors hover:text-ink disabled:opacity-50"
              >
                {t("common.cancel")}
              </button>
              <Button type="submit" variant="primary" disabled={creatingGroup || newGroupMemberIds.size < 2}>
                {creatingGroup ? t("dash.creating") : t("dash.create")}
              </Button>
            </div>
          </form>
        </div>
      )}
    </div>
  );
}
