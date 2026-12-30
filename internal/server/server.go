package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/blob"
	"github.com/loppo-llc/kojo/internal/cloudbackup"
	"github.com/loppo-llc/kojo/internal/configdir"
	"github.com/loppo-llc/kojo/internal/eventbus"
	"github.com/loppo-llc/kojo/internal/extpkg"
	"github.com/loppo-llc/kojo/internal/filebrowser"
	gitpkg "github.com/loppo-llc/kojo/internal/git"
	"github.com/loppo-llc/kojo/internal/notify"
	"github.com/loppo-llc/kojo/internal/peer"
	"github.com/loppo-llc/kojo/internal/selfupdate"
	"github.com/loppo-llc/kojo/internal/session"
	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/store/secretcrypto"
	"github.com/loppo-llc/kojo/internal/thumbnail"
	"github.com/loppo-llc/kojo/internal/tts"
)

func init() {
	// Register video MIME types as fallback for systems where the OS MIME
	// database is missing or incomplete (e.g. minimal Linux containers).
	// mime.AddExtensionType is a no-op if the type is already registered.
	for ext, ct := range map[string]string{
		".mp4":  "video/mp4",
		".webm": "video/webm",
		".mov":  "video/quicktime",
		".avi":  "video/x-msvideo",
		".mkv":  "video/x-matroska",
		".ogv":  "video/ogg",
		".flv":  "video/x-flv",
		".wmv":  "video/x-ms-wmv",
		".m4v":  "video/x-m4v",
	} {
		mime.AddExtensionType(ext, ct)
	}
}

// httpErrorLogWriter routes net/http's internal error lines onto slog.
// "TLS handshake error" lines are demoted to Debug: on the tsnet-TLS
// public listener a single misbehaving tailnet device with a broken
// TLS stack retries forever and would otherwise spam a line per
// attempt into the default logger. Everything else (aborted handlers,
// hijack failures, …) stays visible at Warn.
type httpErrorLogWriter struct {
	logger *slog.Logger
}

func (w *httpErrorLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") {
		w.logger.Debug(msg)
	} else {
		w.logger.Warn(msg)
	}
	return len(p), nil
}

// httpServerErrorLog wraps httpErrorLogWriter in the *log.Logger shape
// http.Server.ErrorLog expects. No prefix / flags — slog adds its own
// timestamp and level.
func httpServerErrorLog(logger *slog.Logger) *log.Logger {
	return log.New(&httpErrorLogWriter{logger: logger}, "", 0)
}

// wsOriginPatterns lists allowed WebSocket origins for both session and agent endpoints.
var wsOriginPatterns = []string{"100.*.*.*", "*.ts.net", "localhost:*", "127.0.0.1:*"}

type Server struct {
	goalHandoffBarriers sync.Map // op -> passive source adapter completion barrier
	goalStopFences      sync.Map // emergency in-memory stop fence when durable storage is unavailable
	sessions            *session.Manager
	agents              *agent.Manager
	groupdms            *agent.GroupDMManager
	threads             *agent.ThreadManager
	external            *externalState
	externalChat        *externalChatRouter
	// extensions is the kojo extension-package registry (packages
	// installed from a git URL). Nil on PeerOnly daemons and when
	// the registry directory could not be opened; every handler
	// degrades to 503 rather than panicking.
	extensions *extpkg.Manager
	// slackMigration moves leftover built-in Slack bot state into the
	// slack extension package (see slack_migration.go). Nil on a
	// PeerOnly daemon, which never ran the built-in bot.
	slackMigration *slackMigration
	// extSupervisor owns the extension service processes. Nil until
	// StartExtensions runs (i.e. until the API listener is bound).
	extSupervisor  *extpkg.Supervisor
	extensionChats extensionChatSessions
	// extensionEvents holds the connected ext-chat/events streams.
	extensionEvents extensionEventHub
	// threadSpawns rate-limits agent-initiated thread spawns.
	threadSpawns threadSpawnLimiter
	// extensionChatBackend replaces externalChat behind the extension
	// chat routes. Tests set it; it is nil in a running daemon.
	extensionChatBackend extensionChatBackend
	files                *filebrowser.Browser
	git                  *gitpkg.Manager
	notify               *notify.Manager
	blob                 *blob.Store    // native blob API (Phase 3); nil disables /api/v1/blob/...
	blobMaxPutBytes      int64          // per-PUT body cap; 0 = defaultBlobMaxPutBytes
	events               *eventbus.Bus  // invalidation broadcast (Phase 4); nil disables /api/v1/events
	peerID               *peer.Identity // local peer identity (Phase G); nil disables /api/v1/peers
	// peerOnly mirrors Config.PeerOnly so read handlers can tell a
	// Hub (false) from a daemon peer (true) — e.g. to stamp the
	// role field on GET /api/v1/peers rows.
	peerOnly bool
	// hubDeviceID resolves the Hub's device_id on a PeerOnly daemon
	// (wired from peer.Discovery). Nil or "" means not yet known.
	hubDeviceID atomic.Pointer[func() string]
	peerEvents  *peer.EventBus // cross-peer status push bus (§3.10); nil disables /api/v1/peers/events
	// peerPresence tracks which paired peers currently hold a live
	// /api/v1/peers/events WS against this daemon. handlePeerEventsWS
	// Add/Removes the deviceID; OfflineSweeper consults it so a peer
	// with an open WS is never flipped offline by sample-based aging.
	// nil disables the presence-aware path (handler degrades to
	// last_seen-only). Wired via Config.PeerPresence.
	peerPresence   *peer.Presence
	requireIfMatch bool // 428 on missing If-Match (docs §3.5 transition)
	// onAgentSynced is fired by handlePeerAgentSync after the
	// store rows commit. ONLY the minimum side effects that are
	// safe even if the orchestrator later aborts the switch
	// belong here — currently: agent.Manager in-memory reload so
	// /api/v1/agents/{id} surfaces the new row immediately.
	// Token adoption + AgentLockGuard.AddAgent are deferred to
	// onAgentSyncFinalized, fired by the orchestrator AFTER
	// complete (see handleAgentHandoffFinalize), so an aborted
	// switch doesn't leave target peer with stale runtime state.
	onAgentSynced func(ctx context.Context, agentID string) error
	// onAgentSyncFinalized runs after the source's complete/drain and the
	// target's durable acceptance. It adopts the agent token, registers Guard
	// with the accepted lock token, and activates runtime side channels.
	// allowedProxy is the resolved response-surface Hub (not necessarily the
	// immediate source). Arrival dispatch happens in the HTTP handler after
	// this hook and optional transcript tail application. opID binds retries.
	// Returns tokenReissued=true when rawToken was empty and the
	// hook auto-re-issued a fresh agent token on this peer (Task A
	// auto-repair) — surfaced in the arrival prompt so the agent
	// knows no manual re-issue is needed.
	onAgentSyncFinalized func(ctx context.Context, agentID, rawToken, allowedProxy, opID string) (tokenReissued bool, err error)
	// onAgentReleasedAsSource fires after the orchestrator's
	// successful complete + finalize. Source peer drops the
	// agent from its local AgentLockGuard so a target lease
	// expiry doesn't trigger a re-Acquire from here. Set by
	// cmd/kojo/main.go via SetOnAgentReleasedAsSource.
	onAgentReleasedAsSource func(ctx context.Context, agentID string)
	// onAgentForceReclaimed fires after the operator-driven
	// force-reclaim path rewrites agent_locks back to this host.
	// cmd/kojo wires it to AgentLockGuard.AddAgent +
	// agentMgr.ActivateAgentRuntime so the chat surface comes
	// back up without a daemon restart. Set via
	// SetOnAgentForceReclaimed.
	onAgentForceReclaimed func(ctx context.Context, agentID string)
	// onLocalAgentActivated fires when this daemon creates or
	// re-activates an agent that is immediately owned locally
	// (create / fork / unarchive). cmd/kojo wires it to
	// AgentLockGuard.AddAgent so agents born after daemon boot get
	// a live agent_locks row without waiting for a restart.
	onLocalAgentActivated func(ctx context.Context, agentID string)
	// onLocalAgentDeactivated fires when this daemon archives or
	// deletes a locally-owned agent. cmd/kojo wires it to
	// AgentLockGuard.RemoveAgent so inactive agents stop refreshing
	// runtime ownership leases.
	onLocalAgentDeactivated func(ctx context.Context, agentID string)
	// Queue-and-forward drain scheduler state (handoff_queue_handlers.go).
	// One drain pass in flight at a time; triggers that land mid-pass
	// set the rerun flag instead of stacking goroutines.
	handoffDrainMu      sync.Mutex
	handoffDrainRunning bool
	handoffDrainAgain   bool
	// handoffDrainBackoff / handoffDrainTimer implement the
	// self-scheduled retry: while rows remain queued after a pass,
	// a timer re-arms the drain with exponential backoff. External
	// kicks reset the backoff and cancel the pending timer. Both
	// guarded by handoffDrainMu.
	handoffDrainBackoff time.Duration
	handoffDrainTimer   *time.Timer
	// handoffDrainStopping is set by Shutdown: no new drain passes
	// start, the retry timer stays cancelled, and if a pass is in
	// flight handoffDrainStopped (created lazily by Shutdown) is
	// closed when it exits so Shutdown can wait before the store
	// closes. Guarded by handoffDrainMu.
	handoffDrainStopping bool
	handoffDrainStopped  chan struct{}
	// handoffDrainCancel aborts the in-flight drain pass's context
	// (HTTP forwards + store reads) so Shutdown doesn't have to wait
	// out a 30s holder dial before the store closes. Guarded by
	// handoffDrainMu.
	handoffDrainCancel context.CancelFunc
	// handoffDelivering is the in-process claim set: queue ids
	// currently being delivered by the drain. The owner cancel
	// endpoint refuses (409) ids in this set so "cancelled but
	// delivered anyway" cannot happen — cancel either wins before
	// the claim (the drain re-checks row existence and skips) or is
	// told delivery is already in flight. Guarded by handoffDrainMu.
	handoffDelivering map[string]struct{}
	// handoffArrivalCaps are one-time Hub-minted capabilities carried only on
	// the private Hub→holder turn and holder→Hub callback paths.
	handoffArrivalMu   sync.Mutex
	handoffArrivalCaps map[string]*handoffArrivalCapability
	// pendingFinalizeLocks serializes retries of one target-side finalize op.
	// Without this, overlapping requests can make one path choose legacy
	// fallback while another concurrently admits the origin conversation.
	pendingFinalizeMu    sync.Mutex
	pendingFinalizeLocks map[pendingSyncKey]*pendingFinalizeLock
	// onAgentRuntimePurged fires after the inter-peer state
	// probe self-heal path (PurgeAgentRuntimeStateForRetry)
	// deletes the local agent_locks row + handoff markers. The
	// DB is clean, but the in-memory AgentLockGuard.desired set
	// and runtime side channels (cron / notify) still
	// reference the agent — leaving them attached would let the
	// guard's refresh loop re-Acquire the just-deleted lock
	// with a stale view. cmd/kojo wires this to
	// AgentLockGuard.RemoveAgent + Manager.TeardownAgentRuntime.
	// DOES NOT write the handoff/released marker (that's the
	// source-release path's job; purge is target-side cleanup).
	onAgentRuntimePurged func(ctx context.Context, agentID string)
	// Force-reclaim notice retry loop (reclaim_notice.go).
	reclaimNoticeOnce   sync.Once
	reclaimNoticeChOnce sync.Once
	reclaimNoticeKick   chan struct{}
	// pendingAgentSyncs holds the per-op state delivered by
	// /api/v1/peers/agent-sync until the matching finalize or
	// drop call arrives. Keyed by (agent_id, op_id) so a
	// late-arriving drop from an aborted switch can't erase a
	// fresh retry's pending entry — the orchestrator mints a
	// random op_id at sync-dispatch time and replays the same
	// id on its finalize/drop. Guarded by pendingTokensMu.
	pendingAgentSyncs map[pendingSyncKey]pendingSyncEntry
	pendingTokensMu   sync.Mutex
	// pendingSyncKEK is the 32-byte envelope key used to seal
	// pendingAgentSyncs entries into kv so a daemon restart
	// between agent-sync and finalize doesn't drop the raw
	// token. Nil disables persistence — the map remains
	// in-memory-only and a restart strands the pending op
	// (orchestrator retries the whole switch). Set via
	// Config.PendingSyncKEK; main.go feeds the same KEK that
	// peer.LoadOrCreate uses.
	pendingSyncKEK []byte
	// pendingSyncDB is the kv handle used to persist
	// pendingAgentSyncs entries. New() copies it from cfg.Store
	// (the same handle session.Manager gets) so the persistence
	// path doesn't depend on an agent.Manager — tests can wire a
	// bare *store.Store without spinning up a Manager.
	pendingSyncDB  *store.Store
	logger         *slog.Logger
	mux            *http.ServeMux
	httpSrv        *http.Server // public (Owner-trusted) listener
	authSrv        *http.Server // agent-facing auth-required listener (lazy, loopback)
	authTsnetSrv   *http.Server // peer-mode primary listener (lazy, tsnet+auth+tailnet identity)
	authMu         sync.Mutex
	devMode        bool
	version        string
	idempSweepOnce sync.Once // guards StartIdempotencySweep
	// nodeKeyResolver maps an HTTP request's RemoteAddr to the
	// calling node's Tailscale NodeKey. cmd/kojo wires this from
	// tsnet.LocalClient.WhoIs AFTER server.New returns — tsnet
	// binding happens later in the boot sequence, so the field is
	// set via SetNodeKeyResolver and protected by identityMu.
	nodeKeyResolver func(ctx context.Context, remoteAddr string) (string, error)
	// selfNodeKey is the local kojo's own Tailscale NodeKey. The
	// tsnet identity middleware promotes a request whose
	// WhoIs-resolved key matches this value to RoleOwner ("Tailscale
	// reach == Owner"). Empty disables the promotion. Settable via
	// SetSelfNodeKey for the same reason as nodeKeyResolver.
	selfNodeKey string
	// unsafePeer collapses the tsnet identity check. Every caller
	// becomes RolePeer (on a peer daemon) or RoleOwner (on the Hub
	// when the listener is the public one). Wired from --unsafe.
	unsafePeer bool
	// externalChatRelays authorizes short-lived Hub callbacks for files
	// produced by an agent during a remotely dispatched external chat turn.
	externalChatRelays *externalChatRelayRegistry
	// keyedBg holds remote keyed background continuation state: holder-side
	// buffered turns awaiting the Hub's attach, Hub-side notify dedup.
	// Zero value is ready to use.
	keyedBg keyedBgRegistry
	// externalChatAttachmentAcks holds the application-level acknowledgement
	// for holder-produced attachment events until the Hub response adapter has
	// accepted their metadata. It is an embedded value so zero-value test
	// Servers get the same safe lazy initialization as production Servers.
	externalChatAttachmentAcks externalChatAttachmentAckRegistry
	// identityMu guards nodeKeyResolver + selfNodeKey, both of
	// which can be (re)wired after server construction.
	identityMu sync.RWMutex

	// thumbPurgeDone is closed on Shutdown to stop the background
	// thumbnail-cache sweeper goroutine.
	thumbPurgeDone chan struct{}

	// ttsSweepDone is closed on Shutdown to stop the background
	// TTS-cache sweeper goroutine.
	ttsSweepDone chan struct{}

	// chunkedAgentSyncs accumulates in-flight chunked agent-sync
	// uploads keyed by op_id. Populated by handlePeerAgentSyncChunkedBegin,
	// extended by handlePeerAgentSyncChunkedChunk, drained by
	// handlePeerAgentSyncChunkedCommit. Guarded by chunkedSyncMu.
	// A background sweeper expires entries idle past chunkedSyncEntryTTL
	// so an abandoned upload doesn't pin memory forever.
	chunkedAgentSyncs map[string]*chunkedSyncEntry
	chunkedSyncMu     sync.Mutex
	// chunkedSyncSweepDone is closed on Shutdown to stop the sweeper.
	chunkedSyncSweepDone chan struct{}

	// mirrorRefreshDone is closed on Shutdown to stop the background
	// remote_message_mirror push-refresher (mirror_refresher.go).
	// mirrorRefreshStopped is closed by the refresher goroutine on
	// exit so Shutdown can wait for in-flight store writes to finish
	// before agents.Shutdown() closes the DB. nil when the refresher
	// was never started (peer-only mode / tests).
	mirrorRefreshDone    chan struct{}
	mirrorRefreshStopped chan struct{}

	// restartTrigger, when set via SetRestartTrigger, is invoked by
	// POST /api/v1/system/restart after every agent chat has drained.
	// cmd/kojo wires it to "mark restart intent + cancel the signal
	// ctx" so the restart reuses the ordered graceful-shutdown path.
	// Returns false when the intent was refused (a signal-initiated
	// shutdown was already in flight) so the caller can skip
	// restart-coupled side effects like the wake marker.
	// nil (tests, windows) → the endpoint returns 501.
	restartTrigger func() bool
	restartMu      sync.Mutex
	// restartPending dedups concurrent restart requests; cleared only
	// if the drain times out and the restart aborts.
	restartPending atomic.Bool
	// restartLastOutcome / restartLastError record the result of the most
	// recent restart drain so GET /api/v1/system/restart can report why a
	// restart aborted. "none" until the first abort; "aborted" with the
	// blocker-bearing error after a drain timeout. Guarded by restartMu.
	restartLastOutcome string
	restartLastError   string
	// repoDir is the source checkout POST /api/v1/system/rebuild runs
	// `make build` in. Empty disables the rebuild endpoint (409).
	// Wired from Config.RepoDir ($KOJO_REPO_DIR).
	repoDir string
	// rebuildRunning guards against concurrent rebuilds (→ 409).
	rebuildRunning atomic.Bool

	// updateChecker polls GitHub Releases and applies in-place binary
	// swaps for GET/POST /api/v1/system/update. Nil (tests, unsupported
	// wiring) degrades GET to {"supported":false} and POST to 501.
	updateChecker *selfupdate.Checker
	cloudBackup   *cloudbackup.Manager

	// hubBinary* memoize the SHA-256 of the Hub executable advertised
	// in hub-info and served by GET /api/v1/peers/binary. Guarded by
	// hubBinaryMu. Keyed by (path, size, mtime) so a rebuild or
	// self-update that rewrites the file without restarting this
	// process recomputes; a prior failure leaves hubBinaryOK false so
	// the next request retries rather than caching the miss forever.
	// hubBinaryWarned suppresses repeated Warn logs on persistent
	// open/hash failure.
	hubBinaryMu         sync.Mutex
	hubBinaryCachedPath string
	hubBinarySize       int64
	hubBinaryMtime      time.Time
	hubBinaryDigest     string
	hubBinaryOK         bool
	hubBinaryWarned     bool
}

type Config struct {
	Addr           string
	DevMode        bool
	Logger         *slog.Logger
	StaticFS       fs.FS // embedded web/dist files for production
	Version        string
	NotifyManager  *notify.Manager
	AgentManager   *agent.Manager
	GroupDMManager *agent.GroupDMManager
	ThreadManager  *agent.ThreadManager
	// BlobStore is optional; when nil, /api/v1/blob/... routes are not
	// registered. Phase 3 wires it in cmd/kojo/main.go.
	BlobStore *blob.Store
	// MaxBlobPutBytes overrides the per-PUT body cap. 0 = use the
	// package default (256MB). Tests pass a small cap so they can
	// exercise the 413 path without allocating hundreds of megabytes.
	MaxBlobPutBytes int64
	// EventBus is the invalidation broadcaster. When non-nil, the server
	// registers `GET /api/v1/events` (WebSocket) and exposes
	// Server.PublishEvent for write handlers. When nil, both the route
	// and PublishEvent become no-ops.
	EventBus *eventbus.Bus
	// Store is the kv-backed handle the session.Manager uses for
	// runtime persistence (Phase 2c-2 slice 28). Pass nil to disable
	// session persistence — tests that exercise non-session routes
	// can leave it nil; the production wiring in cmd/kojo/main.go
	// always passes the AgentManager's *store.Store handle.
	Store *store.Store
	// PeerIdentity is the local peer's stable {device_id, pubkey,
	// privkey} (Phase G). When non-nil the server registers
	// /api/v1/peers and uses DeviceID to flag the "self" row in list
	// responses + reject self-deletion. Nil disables the entire peers
	// API (test wiring + builds where peer identity load failed).
	PeerIdentity *peer.Identity
	// RequireIfMatch enables the docs §3.5 transition: every write
	// path that supports optimistic concurrency refuses requests
	// without an If-Match header (428 Precondition Required) instead
	// of allowing the legacy "best-effort" pass-through. Off by
	// default — operators flip it once their clients have all caught
	// up. cmd/kojo/main.go reads $KOJO_REQUIRE_IF_MATCH=1 to set this.
	RequireIfMatch bool
	// PeerEvents is the in-memory pub/sub for peer_registry
	// status mutations (docs §3.10). When non-nil the server
	// registers /api/v1/peers/events and the registrar /
	// OfflineSweeper publish to it on every status change.
	// Nil disables the cross-peer push surface.
	PeerEvents *peer.EventBus
	// PeerPresence is the in-memory active-connection set the events
	// WS handler maintains and the OfflineSweeper consults. Optional;
	// when nil the handler still touches last_seen periodically (so
	// the sample-based aging path keeps working) but the sweeper has
	// no way to skip an active connection on a flaky uplink.
	PeerPresence *peer.Presence
	// PeerOnly switches the server into the daemon-mode shape used
	// by `kojo --peer`. The §3.7 device-switch slice promoted this
	// from "minimal peer surface" to a full peer: agent runtime,
	// agent-facing routes, sessions, files, git, the inter-peer
	// surface — all registered — that's how a switch
	// can land the agent CLI on this host. What stays Hub-only
	// and 404s on a peer:
	//   - peer-registry mutation (POST/PATCH/DELETE on
	//     /api/v1/peers): pairing is an operator workflow, not
	//     something an agent or peer drives.
	//   - static SPA / dev proxy: peer hosts have no Web UI.
	// The auth middleware chain stays the same — RolePeer requests
	// arriving over tsnet get stamped by TailnetIdentityMiddleware
	// (peer_registry hit) via ServeAuthTsnet, and the agent
	// loopback listener keeps its Bearer-based AuthMiddleware.
	PeerOnly bool

	// V0LegacyDir, when non-empty, enables the session store's v0
	// fallback: on kv miss + no v1-dir sessions.json, Load() reads
	// <V0LegacyDir>/sessions.json and mirrors it into kv so the v0
	// → v1 cutover can reattach live tmux panes. The v0 file is
	// never unlinked from this path (rollback + `kojo --clean v0`
	// territory). Empty disables v0 fallback — supply "" on --fresh
	// / pure new-install paths where v0 data must not leak in.
	// cmd/kojo/main.go fills this from configdir.V0Path() iff the
	// startup gate observed v1Complete=true (migration done).
	V0LegacyDir string
	// PendingSyncKEK is the 32-byte envelope key used to seal
	// per-op state in pendingAgentSyncs into kv so the raw
	// $KOJO_AGENT_TOKEN survives a daemon restart between
	// agent-sync and finalize. main.go threads in the same KEK
	// it loaded via secretcrypto.LoadOrCreateKEK for the peer
	// identity row. Nil disables persistence (in-memory map
	// only); a restart with a pending op forces the
	// orchestrator to re-run the whole switch.
	PendingSyncKEK []byte
	// Unsafe disables Tailscale identity verification. Every caller
	// is admitted as RolePeer on a peer daemon, or as RoleOwner on
	// the public Hub listener. Intended for LAN dev / docker / CI
	// deployments. cmd/kojo gates this on the --unsafe flag and
	// refuses to start when --unsafe is OFF but no NodeKeyResolver
	// is available (i.e. the operator forgot to opt in).
	Unsafe bool

	// RepoDir is the source checkout POST /api/v1/system/rebuild runs
	// `make build` in, then copies the built binary over
	// os.Executable() (in-place deploy). Empty disables the endpoint
	// (returns 409). cmd/kojo reads $KOJO_REPO_DIR to set this.
	RepoDir string

	// UpdateChecker is the process-wide GitHub Releases checker used by
	// GET/POST /api/v1/system/update. Nil disables the endpoints
	// (GET returns supported:false; POST returns 501). cmd/kojo always
	// wires one so the API answers even when the periodic loop is off.
	UpdateChecker *selfupdate.Checker

	// CloudBackup manages encrypted restic snapshots of kojo's state and
	// provider transcripts. Nil disables /api/v1/system/cloud-backup* (501).
	CloudBackup *cloudbackup.Manager
}

func New(cfg Config) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	// session.Manager runs on Hub AND on --peer. The §3.7 device
	// switch hands agent runtime ownership to the target peer at
	// complete time; the target then needs a session.Manager to
	// spawn the agent CLI via tmux/PTY. The historical
	// "peer is daemon-only" stance (commit 94875f7) is rolled
	// back here — leaving session.Manager nil on peer would
	// mean the agent can never actually run there.
	//
	// Caveat: session.Manager's platformInit calls
	// cleanupOrphanedTmuxSessions which kills every `kojo_*`
	// tmux session not in its own known set. Running --peer on
	// the SAME host as a separate Hub instance would have the
	// peer wipe out the Hub's live PTYs. That configuration is
	// unsupported (run one kojo per host); the regular cross-
	// machine peer setup is unaffected.
	sessMgr := session.NewManager(logger, cfg.Store, session.ManagerOptions{
		V0LegacyDir: cfg.V0LegacyDir,
	})
	if baseURL := os.Getenv("CUSTOM_API_BASE_URL"); baseURL != "" {
		sessMgr.SetCustomBaseURL(baseURL)
	}
	// gemini PTY sessions (OpenCode TUI) start only through the agent
	// package's isolated launcher (kojo-managed OpenCode home + key via
	// env); without an agent manager session.Manager refuses the tool.
	if am := cfg.AgentManager; am != nil {
		sessMgr.SetToolLauncher("gemini-api", func(req session.ToolLaunchRequest) (session.ToolLaunch, error) {
			path, args, cleanup, err := am.GeminiPTYLaunch(req.ToolPath, req.WorkDir, req.Args)
			if err != nil {
				return session.ToolLaunch{}, err
			}
			return session.ToolLaunch{Path: path, Args: args, Cleanup: cleanup}, nil
		})
		sessMgr.SetToolReaper("gemini-api", am.GeminiPTYReap)
	}

	s := &Server{
		external:             newExternalState(),
		peerOnly:             cfg.PeerOnly,
		sessions:             sessMgr,
		agents:               cfg.AgentManager,
		groupdms:             cfg.GroupDMManager,
		threads:              cfg.ThreadManager,
		files:                filebrowser.New(logger),
		git:                  gitpkg.New(),
		notify:               cfg.NotifyManager,
		blob:                 cfg.BlobStore,
		blobMaxPutBytes:      cfg.MaxBlobPutBytes,
		events:               cfg.EventBus,
		peerID:               cfg.PeerIdentity,
		peerEvents:           cfg.PeerEvents,
		peerPresence:         cfg.PeerPresence,
		requireIfMatch:       cfg.RequireIfMatch,
		pendingSyncKEK:       cfg.PendingSyncKEK,
		pendingSyncDB:        cfg.Store,
		logger:               logger,
		devMode:              cfg.DevMode,
		version:              cfg.Version,
		repoDir:              cfg.RepoDir,
		updateChecker:        cfg.UpdateChecker,
		cloudBackup:          cfg.CloudBackup,
		unsafePeer:           cfg.Unsafe,
		externalChatRelays:   newExternalChatRelayRegistry(),
		thumbPurgeDone:       make(chan struct{}),
		ttsSweepDone:         make(chan struct{}),
		chunkedAgentSyncs:    make(map[string]*chunkedSyncEntry),
		chunkedSyncSweepDone: make(chan struct{}),
	}
	if s.agents != nil {
		s.agents.SetModelSwitchContinuer(s.continueThreadAfterModelSwitch)
	}
	go s.runChunkedSyncSweeper()
	// Queue-and-forward: drain anything left queued across a
	// restart. A holder that was already online when the hub came
	// back would otherwise never trigger delivery (its
	// offline→online transition happened while we were down).
	s.kickHandoffQueueDrain()
	// Push-refresh the remote message mirror while holders are online so
	// the offline read fallback serves recent data (mirror_refresher.go).
	// Hub-side concern only: a peer-only daemon never serves the mirror
	// read fallback, so don't have it crawl other peers.
	if !cfg.PeerOnly {
		s.mirrorRefreshDone = make(chan struct{})
		s.mirrorRefreshStopped = make(chan struct{})
		go s.runMirrorRefresher()
	}
	// Sweep aged thumbnail-cache entries in the background. The cache is
	// keyed by (path, mtime, size, dimensions) so an edited image
	// produces a new entry — without periodic purge the cache would grow
	// without bound on long-running deployments.
	thumbnail.StartPurger(s.thumbPurgeDone)

	// External chat turns (group DM one-shots, extension chat) go
	// through a router that dispatches to whichever device holds the
	// agent. PeerOnly skips this: the daemon-only peer is an
	// inbound-traffic terminus, not an agent host.
	if s.agents != nil && !cfg.PeerOnly {
		s.externalChat = newExternalChatRouter(s)
		if s.groupdms != nil {
			s.groupdms.SetOneShotRouter(s.externalChat.ChatOneShot)
		}
		if s.threads != nil {
			s.threads.SetOneShotRouter(s.externalChat.ChatOneShot)
			s.threads.SetOneShotSteerRouter(s.externalChat.SteerOneShot)
		}
	}

	// Extension-package registry. PeerOnly skips it: a daemon-only
	// peer hosts no agents, so it must not run a second copy of an
	// extension that the Hub already runs. A failure here is logged and leaves the
	// registry nil — the rest of the daemon must still start.
	if !cfg.PeerOnly {
		extRoot := filepath.Join(configdir.Path(), "extensions")
		extMgr, err := extpkg.NewManager(extRoot, cfg.Version, logger)
		if err != nil {
			logger.Error("extension registry unavailable", "root", extRoot, "error", err)
		} else {
			s.extensions = extMgr
			if s.agents != nil {
				if creds := s.agents.Credentials(); creds != nil {
					extMgr.SetSecretStore(creds)
				}
			}
		}
		// Built even when the registry failed to open: the Owner is
		// then told why Slack is not running instead of being told
		// nothing.
		if s.agents != nil {
			if creds := s.agents.Credentials(); creds != nil {
				s.slackMigration = newSlackMigration(s.agents, creds, s.extensions, logger, s.publishExtensionsChanged)
			}
		}
	}

	// send push notification when an agent finishes its response.
	// PeerOnly skips this wiring: the peer doesn't host agents, so
	// OnChatDone would never fire — but more importantly, even if
	// the Hub forwarded a chat event through the peer surface
	// somehow, the peer must not push out a duplicate web-push.
	if s.notify != nil && s.agents != nil && !cfg.PeerOnly {
		s.agents.OnChatDone = func(ag *agent.Agent, msg *agent.Message) {
			s.notify.Send(fitPushPayload(map[string]any{
				"type":    "agent_chat_done",
				"agentId": ag.ID,
				// cap name and preview to stay well under the 2048-byte
				// encrypted record budget enforced by the push provider.
				"name":    truncateUTF8(ag.Name, 80),
				"preview": truncateUTF8(msg.Content, 200),
			}))
		}
	}

	// Push notification for a completed side-thread turn: threads run through
	// ThreadManager's one-shot path, which never reaches OnChatDone. threadId
	// lets the service worker open the thread directly.
	if s.notify != nil && s.threads != nil && !cfg.PeerOnly {
		s.threads.OnThreadReply = func(agentID, threadID string, msg *agent.ThreadMessage) {
			name := msg.AgentName
			if name == "" {
				name = agentID
			}
			var threadName string
			if th, ok := s.threads.Get(threadID); ok {
				threadName = th.Name
			}
			s.notify.Send(fitPushPayload(map[string]any{
				"type":       "agent_chat_done",
				"agentId":    agentID,
				"threadId":   threadID,
				"name":       truncateUTF8(name, 80),
				"threadName": truncateUTF8(threadName, 40),
				"preview":    truncateUTF8(msg.Content, 200),
			}))
		}
	}

	// send push notification when an agent's running turn raises an
	// AskUserQuestion prompt it's waiting on a human to answer. Same
	// PeerOnly guard as OnChatDone above — the peer never hosts agents, so
	// this would never fire there, but skip it explicitly for clarity and
	// to avoid a duplicate push if that ever changes.
	if s.notify != nil && s.agents != nil && !cfg.PeerOnly {
		s.agents.OnQuestionRaised = func(agentID string) {
			name := agentID
			if ag, ok := s.agents.Get(agentID); ok {
				name = ag.Name
			}
			payload, _ := json.Marshal(map[string]any{
				"type":    "agent_awaiting_input",
				"agentId": agentID,
				"name":    truncateUTF8(name, 80),
			})
			s.notify.Send(payload)
		}
	}

	// send push notification when an agent pages the operator via
	// POST /agents/{id}/attention. Unlike agent_awaiting_input the turn
	// is NOT blocked — this is "come look when you can". Same PeerOnly
	// guard as the hooks above.
	if s.notify != nil && s.agents != nil && !cfg.PeerOnly {
		s.agents.OnAttentionRaised = func(agentID, reason string, at time.Time) {
			name := agentID
			if ag, ok := s.agents.Get(agentID); ok {
				name = ag.Name
			}
			payload, _ := json.Marshal(map[string]any{
				"type":    "agent_attention",
				"agentId": agentID,
				"name":    truncateUTF8(name, 80),
				"reason":  truncateUTF8(reason, 200),
				"at":      at.UnixMilli(),
			})
			s.notify.Send(payload)
		}
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux, cfg)
	s.mux = mux

	// Start the TTS cache sweep at process startup so a stale cache
	// from a previous run is trimmed before the first synthesize call.
	tts.StartCacheSweep(s.ttsSweepDone)

	// Middleware order (innermost first):
	//
	//   mux
	//     ← idempotencyMiddleware
	//     ← remoteAgentProxyMiddleware
	//     ← sessionPeerProxyMiddleware (when peer surface is wired)
	//     ← auth.EnforceMiddleware  (route-level allowlist for RolePeer)
	//     ← auth.TailnetIdentityMiddleware  (WhoIs → Principal)
	//
	// TailnetIdentityMiddleware runs first so the Principal is
	// stamped before any policy check. On the Hub
	// (PromoteUnknownTailnetToOwner=true) every tailnet caller
	// that reaches the listener — same-host self, paired peer,
	// other tailnet node, and even callers whose WhoIs is
	// transiently unresolved — is stamped RoleOwner; peer_registry
	// is touched only as an async liveness side-effect, never to
	// downgrade the Principal. Rationale: the Hub's tailnet is
	// operator-controlled, paired-peer UI sessions must render
	// identically to on-host Owner, and inter-peer agent-sync runs
	// over tsnet here too (also trusted). The one exception is
	// auth.ErrNodeKeyResolverNotReady — the startup window before
	// SetNodeKeyResolver wires the WhoIs closure — which stays
	// Guest so "no resolver by design" cannot turn into
	// Owner-by-default. --local / --dev branches that contractually
	// want every loopback caller as Owner (i.e. --no-auth) flip
	// cfg.Unsafe instead and bypass the resolver path entirely.
	//
	// On a peer (PromoteUnknownTailnetToOwner=false) the legacy
	// classifier runs: peer_registry hit ⇒ RolePeer for the §3.7
	// surface, miss ⇒ Guest.
	//
	// --unsafe collapses the WhoIs check and stamps RolePeer
	// (peer-mode) or RoleOwner (Hub) unconditionally — LAN / docker
	// / CI / --no-auth escape hatch.
	var st *store.Store
	if s.agents != nil {
		st = s.agents.Store()
	}
	publicHandler := s.idempotencyMiddleware(gzipAPIMiddleware(mux))
	publicHandler = s.remoteAgentProxyMiddleware(publicHandler)
	if s.peerID != nil && st != nil {
		publicHandler = s.sessionPeerProxyMiddleware(publicHandler)
	}
	publicHandler = auth.EnforceMiddleware(publicHandler)
	publicHandler = apiNoStoreDefaultMiddleware(publicHandler)
	publicHandler = auth.TailnetIdentityMiddleware(auth.TailnetIdentityConfig{
		Resolver:        s.resolveNodeKey,
		SelfNodeKeyFunc: s.currentSelfNodeKey,
		Store:           st,
		// Hub public listener: every WhoIs-resolved tailnet
		// caller is Owner — paired peers, unpaired tailnet
		// devices, and inter-peer agent-sync all share the same
		// operator-controlled tailnet trust boundary. The
		// peer-mode daemon leaves this FALSE so peer_registry
		// still classifies callers and unapproved nodes stay
		// Guest.
		PromoteUnknownTailnetToOwner: !cfg.PeerOnly,
		Unsafe:                       cfg.Unsafe,
		UnsafeAsHub:                  !cfg.PeerOnly,
		DenyAddr:                     s.externalDeniedAddr,
		Logger:                       logger,
	})(publicHandler)
	s.httpSrv = &http.Server{
		Addr:              cfg.Addr,
		Handler:           publicHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1MB
		// This is the listener that terminates TLS (tsnet ListenTLS /
		// ServeTLS), so it's the one that can emit "TLS handshake
		// error" spam — route it through slog and demote those lines.
		ErrorLog: httpServerErrorLog(logger),
	}
	s.refreshExternalDeny(context.Background())
	s.initExternalBridge()

	return s
}

func (s *Server) registerRoutes(mux *http.ServeMux, cfg Config) {
	// --peer mode (`kojo --peer`) used to register only the
	// inter-peer endpoints (peers/events, peers/blobs/, peers/pull)
	// and short-circuit here. The §3.7 device-switch slice promotes
	// it to a full peer: agent runtime + agent-facing routes are
	// registered too so a switch can land the agent CLI on this
	// host. Only the Hub-management surface stays Hub-only —
	// gated below with `cfg.PeerOnly`:
	//
	//   - peer_registry mutation (POST/PATCH/DELETE on
	//     /api/v1/peers): pairing is operator workflow, not
	//     something an agent or peer drives.
	//   - static Web UI / dev proxy: peer hosts have no UI.

	// Session routes
	mux.HandleFunc("GET /api/v1/info", s.handleInfo)
	mux.HandleFunc("POST /api/v1/system/restart", s.handleSystemRestart)
	mux.HandleFunc("GET /api/v1/system/restart", s.handleSystemRestartStatus)
	mux.HandleFunc("POST /api/v1/system/rebuild", s.handleSystemRebuild)
	mux.HandleFunc("GET /api/v1/system/update", s.handleSystemUpdateStatus)
	mux.HandleFunc("POST /api/v1/system/update", s.handleSystemUpdate)
	mux.HandleFunc("GET /api/v1/system/cloud-backup", s.handleCloudBackupStatus)
	mux.HandleFunc("PUT /api/v1/system/cloud-backup", s.handleCloudBackupUpdate)
	mux.HandleFunc("POST /api/v1/system/cloud-backup/run", s.handleCloudBackupRun)
	mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.handleDeleteSession)
	mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.handlePatchSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/restart", s.handleRestartSession)
	mux.HandleFunc("GET /api/v1/sessions/{id}/terminal", s.handleTerminalSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/tmux", s.handleTmuxAction)
	mux.HandleFunc("GET /api/v1/sessions/{id}/attachments", s.handleListAttachments)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/attachments", s.handleDeleteAttachment)
	mux.HandleFunc("GET /api/v1/ws", s.handleWebSocket)

	// Directory suggestions
	mux.HandleFunc("GET /api/v1/dirs", s.handleDirSuggest)

	// Custom API model discovery
	mux.HandleFunc("GET /api/v1/custom-models", s.handleCustomModels)
	mux.HandleFunc("POST /api/v1/custom-models", s.handleCustomModels)

	// File browser
	mux.HandleFunc("GET /api/v1/files", s.handleListFiles)
	mux.HandleFunc("GET /api/v1/files/view", s.handleViewFile)
	mux.HandleFunc("GET /api/v1/files/raw", s.handleRawFile)
	mux.HandleFunc("GET /api/v1/files/thumb", s.handleThumbFile)
	mux.HandleFunc("PUT /api/v1/files/content", s.handleWriteFile)

	// File upload
	mux.HandleFunc("POST /api/v1/upload", s.handleUpload)

	// Git
	mux.HandleFunc("GET /api/v1/git/status", s.handleGitStatus)
	mux.HandleFunc("GET /api/v1/git/log", s.handleGitLog)
	mux.HandleFunc("GET /api/v1/git/diff", s.handleGitDiff)
	mux.HandleFunc("POST /api/v1/git/exec", s.handleGitExec)

	// Web Push notifications
	// kv (config / non-secret blob store). Owner-only. Secret rows
	// are daemon-internal — POST/PUT with secret=true is refused.
	if s.agents != nil && s.agents.Store() != nil {
		mux.HandleFunc("GET /api/v1/kv/{namespace}", s.handleListKV)
		mux.HandleFunc("GET /api/v1/kv/{namespace}/{key...}", s.handleGetKV)
		mux.HandleFunc("PUT /api/v1/kv/{namespace}/{key...}", s.handlePutKV)
		mux.HandleFunc("DELETE /api/v1/kv/{namespace}/{key...}", s.handleDeleteKV)
	}

	// Extension packages. Owner-only by default-deny in
	// auth.AllowNonOwner — installing code from a git URL is the
	// most privileged operation kojo exposes, so no agent or peer
	// token may reach it. Registered unconditionally; the handlers
	// answer 503 when the registry is nil.
	mux.HandleFunc("GET /api/v1/external-agents", s.handleListExternalAgents)
	mux.HandleFunc("POST /api/v1/external-agents", s.handleCreateExternalAgent)
	mux.HandleFunc("GET /api/v1/external-agents/{id}", s.handleGetExternalAgent)
	mux.HandleFunc("PATCH /api/v1/external-agents/{id}", s.handlePatchExternalAgent)
	mux.HandleFunc("DELETE /api/v1/external-agents/{id}", s.handleDeleteExternalAgent)
	mux.HandleFunc("POST /api/v1/external-agents/{id}/pairing-code", s.handleExternalPairingCode)
	mux.HandleFunc("POST /api/v1/external-agents/{id}/revoke", s.handleRevokeExternalAgent)
	mux.HandleFunc("PUT /api/v1/external-agents/{id}/push", s.handlePutExternalPush)
	mux.HandleFunc("DELETE /api/v1/external-agents/{id}/push", s.handleDeleteExternalPush)
	mux.HandleFunc("POST /api/v1/external-agents/{id}/push/test", s.handleTestExternalPush)
	mux.HandleFunc("POST /api/v1/external-agents/{id}/push/muse-pair/start", s.handleStartMusePair)
	mux.HandleFunc("POST /api/v1/external-agents/{id}/push/muse-pair/step", s.handleStepMusePair)
	mux.HandleFunc("DELETE /api/v1/external-agents/{id}/push/muse-pair/{pairId}", s.handleCancelMusePair)
	mux.HandleFunc("PUT /api/v1/groupdms/{id}/external-trust", s.handleSetGroupExternalTrust)
	mux.HandleFunc("GET /api/v1/external-nodes", s.handleListExternalNodes)
	mux.HandleFunc("DELETE /api/v1/external-nodes/{node}", s.handleDeleteExternalNode)
	mux.HandleFunc("GET /api/v1/extensions", s.handleListExtensions)
	mux.HandleFunc("POST /api/v1/extensions", s.handleInstallExtension)
	mux.HandleFunc("POST /api/v1/extensions/preview", s.handlePreviewExtension)
	mux.HandleFunc("POST /api/v1/extensions/check-updates", s.handleCheckExtensionUpdates)
	mux.HandleFunc("GET /api/v1/extensions/{id}", s.handleGetExtension)
	mux.HandleFunc("PATCH /api/v1/extensions/{id}", s.handlePatchExtension)
	mux.HandleFunc("DELETE /api/v1/extensions/{id}", s.handleDeleteExtension)
	mux.HandleFunc("POST /api/v1/extensions/{id}/update", s.handleUpdateExtension)
	mux.HandleFunc("GET /api/v1/extensions/{id}/schema", s.handleExtensionSchema)
	mux.HandleFunc("GET /api/v1/extensions/{id}/token", s.handleGetExtensionToken)
	mux.HandleFunc("POST /api/v1/extensions/{id}/token", s.handleRotateExtensionToken)
	mux.HandleFunc("PUT /api/v1/extensions/{id}/config", s.handlePutExtensionConfig)
	mux.HandleFunc("PUT /api/v1/extensions/{id}/agents/{agentId}", s.handlePutExtensionAgentBinding)
	mux.HandleFunc("GET /api/v1/slack-migration", s.handleGetSlackMigration)
	mux.HandleFunc("POST /api/v1/slack-migration/retry", s.handleRetrySlackMigration)
	// Routes an extension calls on itself with its own token.
	mux.HandleFunc("GET /api/v1/extension/secrets", s.handleExtensionSecrets)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat", s.handleExtensionChat)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/steer", s.handleExtensionChatSteer)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/cancel", s.handleExtensionChatCancel)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/question", s.handleExtensionChatQuestion)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/goal-stop", s.handleExtensionChatGoalStop)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/background-stop", s.handleExtensionChatBackgroundStop)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/background-cancel", s.handleExtensionChatBackgroundCancel)
	mux.HandleFunc("POST /api/v1/agents/{id}/ext-chat/handoff-ack", s.handleExtensionChatHandoffAck)
	mux.HandleFunc("GET /api/v1/agents/{id}/model-switch", s.handleGetAgentModelSwitch)
	mux.HandleFunc("POST /api/v1/agents/{id}/model-switch", s.handleAgentModelSwitch)
	mux.HandleFunc("POST /api/v1/agents/{id}/thread-spawn", s.handleAgentThreadSpawn)
	mux.HandleFunc("POST /api/v1/agents/{id}/report", s.handleAgentReport)
	mux.HandleFunc("GET /api/v1/agents/{id}/ext-chat/events", s.handleExtensionChatEvents)
	// UI languages contributed by extensions. Separate from
	// /api/v1/extensions because they are a property of the browser
	// rather than of any one package: the frontend asks "what
	// languages exist" without caring which package supplied them.
	mux.HandleFunc("GET /api/v1/locales", s.handleListLocales)
	mux.HandleFunc("GET /api/v1/locales/{tag}", s.handleGetLocaleMessages)

	// Op-log replay endpoint (§3.13.1). Owner-only. Wired only when
	// the agent store is available — the fencing gate + every
	// dispatch path need it. The endpoint is idempotent at the
	// per-entry level (op_id collisions on INSERT are treated as
	// success) so a peer retrying after a network blip never
	// duplicates rows.
	if s.agents != nil && s.agents.Store() != nil {
		mux.HandleFunc("POST /api/v1/oplog/flush", s.handleOplogFlush)
	}

	mux.HandleFunc("GET /api/v1/push/vapid", s.handleVAPIDKey)
	mux.HandleFunc("POST /api/v1/push/subscribe", s.handlePushSubscribe)
	mux.HandleFunc("POST /api/v1/push/unsubscribe", s.handlePushUnsubscribe)

	// Agent routes
	if s.agents != nil {
		s.registerAgentRoutes(mux)
	}

	// Native blob API (Phase 3 §4.2). Registered only when a Store is
	// wired so the handler never sees a nil store. Listing requires a
	// trailing slash (`/api/v1/blob/<scope>/`) so it is unambiguous
	// against an object whose logical path is empty (which Put rejects).
	if s.blob != nil {
		mux.HandleFunc("GET /api/v1/blob/{scope}/{path...}", s.handleBlobGet)
		mux.HandleFunc("HEAD /api/v1/blob/{scope}/{path...}", s.handleBlobGet)
		mux.HandleFunc("PUT /api/v1/blob/{scope}/{path...}", s.handleBlobPut)
		mux.HandleFunc("DELETE /api/v1/blob/{scope}/{path...}", s.handleBlobDelete)
	}

	// Invalidation broadcast (§3.5 / §4.1). Registered only when an
	// EventBus is wired so the handler never accepts a connection it
	// cannot serve. Auth: gated by OwnerOnlyMiddleware on the public
	// listener; not exposed on the agent-facing listener.
	if s.events != nil {
		mux.HandleFunc("GET /api/v1/events", s.handleEventsWS)
	}

	// Resync cursor companion to /api/v1/events. Registered whenever
	// agents are configured because the store backing it lives behind
	// the agent manager. Peers MUST be able to recover from dropped
	// invalidations; if a deployment ever needs the bus without the
	// cursor (or vice versa), wire a dedicated Store handle.
	if s.agents != nil {
		mux.HandleFunc("GET /api/v1/changes", s.handleChanges)
	}

	// Peer registry HTTP surface. Reads (list / self) are
	// available on every host so an agent or the UI can discover
	// targets; the MUTATION routes (POST register, PATCH metadata,
	// DELETE) are Hub-only — peer pairing is an operator workflow
	// that runs on the Hub.
	if s.peerID != nil && s.agents != nil && s.agents.Store() != nil {
		// The canonical Hub owns external chat connections. A holder peer
		// exposes only the fenced agent-turn endpoint used by the Hub.
		mux.HandleFunc("GET /api/v1/agents/{id}/external-chat/ready", s.handleExternalChatReady)
		mux.HandleFunc("POST /api/v1/agents/{id}/external-chat", s.handleExternalChatText)
		mux.HandleFunc("POST /api/v1/agents/{id}/external-chat/steer", s.handleExternalChatSteer)
		mux.HandleFunc("POST /api/v1/agents/{id}/external-chat/goal-stop", s.handleExternalGoalStop)
		mux.HandleFunc("POST /api/v1/agents/{id}/external-chat/attachment-ack", s.handleExternalChatAttachmentAck)
		mux.HandleFunc("POST /api/v1/agents/{id}/external-chat/file", s.handleExternalChatFile)
		mux.HandleFunc("GET /api/v1/peers", s.handleListPeers)
		mux.HandleFunc("GET /api/v1/peers/self", s.handleGetSelfPeer)
		if !cfg.PeerOnly {
			mux.HandleFunc("POST /api/v1/peers", s.handleRegisterPeer)
			mux.HandleFunc("PATCH /api/v1/peers/{id}", s.handlePatchPeerMetadata)
			mux.HandleFunc("DELETE /api/v1/peers/{id}", s.handleDeletePeer)
			// Peer onboarding (docs/peer-onboarding-plan.md).
			// hub-info + join-request are unauthenticated: the
			// peer has no credential on the Hub yet. Pending
			// management is Owner-only — Settings UI Approve /
			// Reject buttons.
			mux.HandleFunc("GET /api/v1/peers/hub-info", s.handleHubInfo)
			mux.HandleFunc("POST /api/v1/peers/join-request", s.handleJoinRequest)
			mux.HandleFunc("GET /api/v1/peers/join-request/{deviceId}", s.handleJoinRequestPoll)
			mux.HandleFunc("GET /api/v1/peers/pending", s.handleListPeerPending)
			mux.HandleFunc("POST /api/v1/peers/pending/{deviceId}/approve", s.handleApprovePeerPending)
			mux.HandleFunc("POST /api/v1/peers/pending/{deviceId}/reject", s.handleRejectPeerPending)
		}
		// Cross-peer status push (§3.10). Auth: RolePeer (Ed25519-
		// signed inter-peer request) OR RoleOwner. Wired only when
		// the bus is supplied — nil leaves the route unregistered
		// so a misconfigured deploy doesn't accept connections that
		// would never receive events.
		if s.peerEvents != nil {
			mux.HandleFunc("GET /api/v1/peers/events", s.handlePeerEventsWS)
		}
		// Peer auto-update: serve this Hub's own binary so a paired
		// peer on a matching platform can pull a newer build.
		// Auth: RolePeer or RoleOwner (same surface as /peers/events).
		mux.HandleFunc("GET /api/v1/peers/binary", s.handlePeerBinary)
		// Cross-peer blob fetch (§3.7 step 4). Auth: RolePeer or
		// RoleOwner. The path tail is the kojo:// URI of the
		// blob; ParseURI decodes it. Wired only when the blob
		// store is up — without it Get/Head would have nothing
		// to serve.
		if s.blob != nil {
			mux.HandleFunc("GET /api/v1/peers/blobs/", s.handlePeerBlobGet)
			// HEAD is registered alongside GET so the hub's
			// kojo-attach live-read fallback can probe metadata
			// (Content-Length / ETag) without pulling the body.
			// http.ResponseWriter auto-discards body writes for
			// HEAD, so the same handler implementation works
			// unmodified for both methods.
			mux.HandleFunc("HEAD /api/v1/peers/blobs/", s.handlePeerBlobGet)
			// kojo-attach hub ingest: peer-mode daemons PUT
			// agent-generated attachment bodies here so the
			// hub UI can serve them via the regular
			// /api/v1/blob/{scope}/{path} route. Auth is
			// RolePeer + peer_registry.trusted (policy.go);
			// the handler enforces a mandatory body digest.
			mux.HandleFunc("PUT /api/v1/peers/blobs-ingest/", s.handlePeerBlobIngest)
		}
		// Device-switch orchestration (§3.7). Owner-only. The
		// begin/complete/abort triplet drives the blob_refs +
		// agent_locks state machine; the actual cross-peer blob
		// pull happens between begin and complete via the
		// /api/v1/peers/blobs/ endpoint above.
		mux.HandleFunc("POST /api/v1/agents/{id}/handoff/begin", s.handleAgentHandoffBegin)
		mux.HandleFunc("POST /api/v1/agents/{id}/handoff/complete", s.handleAgentHandoffComplete)
		mux.HandleFunc("POST /api/v1/agents/{id}/handoff/abort", s.handleAgentHandoffAbort)
		mux.HandleFunc("POST /api/v1/agents/{id}/handoff/force-reclaim", s.handleAgentHandoffForceReclaim)
		// Agent-self orchestrated switch (begin → pull → complete).
		// Owner OR self-agent; the policy layer enforces the
		// caller-matches-{id} invariant for non-owner principals.
		mux.HandleFunc("POST /api/v1/agents/{id}/handoff/switch", s.handleAgentHandoffSwitch)
		mux.HandleFunc("POST /api/v1/peers/goals/handoff", s.handleGoalHandoffOrigin)
		mux.HandleFunc("GET /api/v1/goal-handoffs/{op}", s.handleGoalHandoffStatus)
		// Target-side pull endpoint that the orchestrator dials.
		// Owner OR RolePeer (the orchestrator signs as its own
		// peer identity); the source-side blob serve at
		// /api/v1/peers/blobs/ above is the receiving end of the
		// per-URI GET loop the handler runs.
		if s.blob != nil {
			mux.HandleFunc("POST /api/v1/peers/pull", s.handlePeerPull)
		}
		// Agent metadata sync (§3.7 step 4-bis). Owner or RolePeer.
		// The orchestrator pushes the source's agent record +
		// persona + memory + transcript + memory_entries here
		// BEFORE the blob pull so target has the row state to
		// spawn the CLI by the time blobs arrive.
		mux.HandleFunc("POST /api/v1/peers/agent-sync", s.handlePeerAgentSync)
		// Chunked agent-sync (begin/chunk/commit). Used when the
		// payload exceeds peerAgentSyncMaxBody so memory pressure
		// stays bounded by one chunk at a time. begin reserves an
		// op_id slot, chunk appends batches of messages /
		// memory_entries / etc., commit drains and applies via the
		// same code path as the single-shot handler.
		mux.HandleFunc("POST /api/v1/peers/agent-sync/chunked/begin", s.handlePeerAgentSyncChunkedBegin)
		mux.HandleFunc("POST /api/v1/peers/agent-sync/chunked/chunk", s.handlePeerAgentSyncChunkedChunk)
		mux.HandleFunc("POST /api/v1/peers/agent-sync/chunked/commit", s.handlePeerAgentSyncChunkedCommit)
		mux.HandleFunc("POST /api/v1/peers/agent-sync/chunked/abort", s.handlePeerAgentSyncChunkedAbort)
		// Incremental device-switch (§3.7). Target reports its
		// max(agent_messages.seq) / max(memory_entries.seq) and
		// the agent / persona / memory etags it currently holds;
		// source uses the response to ship only the delta the
		// target doesn't already have. First-time switch (Known
		// = false) falls back to full sync.
		mux.HandleFunc("POST /api/v1/peers/agent-sync/state", s.handlePeerAgentSyncState)
		// Finalize + drop endpoints for the §3.7 two-phase
		// agent-sync. agent-sync lands rows but defers token
		// adoption + lock guard activation; finalize commits
		// them after the orchestrator's complete succeeds, drop
		// rolls them back on abort.
		mux.HandleFunc("POST /api/v1/peers/agent-sync/finalize", s.handlePeerAgentSyncFinalize)
		mux.HandleFunc("POST /api/v1/peers/handoff/arrival/bind", s.handleHandoffArrivalBind)
		mux.HandleFunc("POST /api/v1/peers/goals/resume", s.handlePeerGoalResume)
		mux.HandleFunc("POST "+keyedBgNotifyPath, s.handlePeerKeyedBackgroundNotify)
		mux.HandleFunc("POST /api/v1/peers/handoff/arrival", s.handleHandoffArrivalContinuation)
		mux.HandleFunc("POST /api/v1/peers/agent-sync/drop", s.handlePeerAgentSyncDrop)
		// Old-holder side of force-reclaim: the reclaiming device tells
		// us to release a runtime we still believe we own.
		mux.HandleFunc("POST "+reclaimedPeerPath, s.handlePeerAgentReclaimed)
	}

	// Static files / dev proxy — Hub only. --peer hosts have no
	// Web UI; leaving the SPA fallback handler off there means
	// the peer's plain-HTTP listener returns 404 for non-API
	// paths instead of 200 with an empty index.html.
	if !cfg.PeerOnly {
		if cfg.DevMode {
			viteURL, _ := url.Parse("http://localhost:5173")
			proxy := httputil.NewSingleHostReverseProxy(viteURL)
			mux.Handle("/", proxy)
		} else if cfg.StaticFS != nil {
			s.registerStaticFiles(mux, cfg.StaticFS)
		}
	}
}

// registerPeerOnlyRoutes is retained as an entry point for the
// peer-mode-routes test fixture; production wiring goes through
// registerRoutes which now serves both Hub and --peer mode in a
// single switch-friendly registration. The function's behavior
// is intentionally a strict subset of registerRoutes — the §3.10
// cross-subscribe feed, the §3.7 cross-peer blob fetch, and the
// pull endpoint — so the existing test continues to assert that
// the minimal inter-peer surface lights up under PeerOnly
// configuration.
func (s *Server) registerPeerOnlyRoutes(mux *http.ServeMux) {
	if s.peerID == nil || s.agents == nil || s.agents.Store() == nil {
		return
	}
	if s.peerEvents != nil {
		mux.HandleFunc("GET /api/v1/peers/events", s.handlePeerEventsWS)
	}
	if s.blob != nil {
		mux.HandleFunc("GET /api/v1/peers/blobs/", s.handlePeerBlobGet)
		mux.HandleFunc("HEAD /api/v1/peers/blobs/", s.handlePeerBlobGet)
		mux.HandleFunc("POST /api/v1/peers/pull", s.handlePeerPull)
	}
}

func (s *Server) registerAgentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/agents/cron-paused", s.handleGetCronPaused)
	mux.HandleFunc("PUT /api/v1/agents/cron-paused", s.handleSetCronPaused)
	mux.HandleFunc("GET /api/v1/agents/directory", s.handleAgentDirectory)
	mux.HandleFunc("GET /api/v1/agents", s.handleListAgents)
	mux.HandleFunc("POST /api/v1/agents", s.handleCreateAgent)
	mux.HandleFunc("GET /api/v1/agents/{id}", s.handleGetAgent)
	mux.HandleFunc("GET /api/v1/agents/{id}/ratelimit", s.handleGetAgentRateLimit)
	mux.HandleFunc("GET /api/v1/agents/{id}/goal", s.handleGetGoal)
	mux.HandleFunc("GET /api/v1/agents/{id}/files", s.handleListAgentFiles)
	mux.HandleFunc("GET /api/v1/agents/{id}/files/view", s.handleViewAgentFile)
	mux.HandleFunc("GET /api/v1/agents/{id}/files/raw", s.handleRawAgentFile)
	mux.HandleFunc("GET /api/v1/agents/{id}/files/thumb", s.handleThumbAgentFile)
	mux.HandleFunc("PUT /api/v1/agents/{id}/files/content", s.handleWriteAgentFile)
	mux.HandleFunc("PATCH /api/v1/agents/{id}", s.handleUpdateAgent)
	mux.HandleFunc("POST /api/v1/agents/{id}/transfer-skips/dismiss", s.handleDismissTransferSkips)
	mux.HandleFunc("POST /api/v1/agents/{id}/reset", s.handleResetAgentData)
	mux.HandleFunc("POST /api/v1/agents/{id}/memory/truncate", s.handleTruncateAgentMemory)
	mux.HandleFunc("POST /api/v1/agents/{id}/messages/{msgId}/rewind", s.handleRewindToMessage)
	mux.HandleFunc("POST /api/v1/agents/{id}/fork", s.handleForkAgent)
	mux.HandleFunc("POST /api/v1/agents/{id}/privilege", s.handlePrivilegeAgent)
	mux.HandleFunc("POST /api/v1/agents/{id}/owner-deputy", s.handleOwnerDeputyAgent)
	mux.HandleFunc("DELETE /api/v1/agents/{id}", s.handleDeleteAgent)
	mux.HandleFunc("POST /api/v1/agents/{id}/unarchive", s.handleUnarchiveAgent)
	mux.HandleFunc("GET /api/v1/agents/{id}/avatar", s.handleGetAvatar)
	mux.HandleFunc("POST /api/v1/agents/{id}/avatar", s.handleUploadAvatar)
	mux.HandleFunc("GET /api/v1/agents/{id}/messages", s.handleGetMessages)
	// HTTP send path (queue-and-forward, §3.7). Local agents inject
	// straight into the chat loop; remote agents with an offline /
	// unreachable holder get queued hub-side (see
	// remoteAgentProxyMiddleware → proxyOrQueueAgentMessage).
	mux.HandleFunc("POST /api/v1/agents/{id}/messages", s.handlePostAgentMessage)
	// Owner-only queued-message inspection / cancel.
	mux.HandleFunc("GET /api/v1/agents/{id}/queued-messages", s.handleListQueuedAgentMessages)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/queued-messages/{qid}", s.handleCancelQueuedAgentMessage)
	mux.HandleFunc("POST /api/v1/agents/{id}/steer", s.handleSteerAgent)
	mux.HandleFunc("POST /api/v1/agents/{id}/answer", s.handleAnswerAgentQuestion)
	mux.HandleFunc("GET /api/v1/agents/{id}/attach-cache", s.handleGetAgentAttachCache)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/attach-cache", s.handleDeleteAgentAttachCache)
	// Agent-raised, non-blocking "look at me" page. POST raises (with an
	// optional one-line reason), GET feeds the chat toast, DELETE clears
	// (the operator dismissing the toast, or the agent retracting it).
	mux.HandleFunc("GET /api/v1/agents/{id}/attention", s.handleGetAgentAttention)
	mux.HandleFunc("POST /api/v1/agents/{id}/attention", s.handleRaiseAgentAttention)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/attention", s.handleClearAgentAttention)
	mux.HandleFunc("PATCH /api/v1/agents/{id}/messages/{msgId}", s.handleUpdateMessage)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/messages/{msgId}", s.handleDeleteMessage)
	mux.HandleFunc("POST /api/v1/agents/{id}/messages/{msgId}/regenerate", s.handleRegenerateMessage)
	// MEMORY.md (singleton per agent). Disk file remains canonical
	// for the CLI process; PUT/DELETE write the file under the per-
	// agent memory-sync gate and then sync the v1 store row so cross-
	// device readers observe the change immediately. If-Match is
	// optional but the editing UI is expected to send it.
	mux.HandleFunc("GET /api/v1/agents/{id}/memory", s.handleGetAgentMemory)
	mux.HandleFunc("PUT /api/v1/agents/{id}/memory", s.handlePutAgentMemory)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/memory", s.handleDeleteAgentMemory)
	// memory_entries (per-agent rolling notes / journals). File on
	// disk under memory/<kind>/<name>.md remains canonical for the
	// CLI; the DB row is the multi-device read path. Body cap 4 MiB
	// per entry; If-Match is optional but the editing UI sends it.
	mux.HandleFunc("GET /api/v1/agents/{id}/memory-entries", s.handleListAgentMemoryEntries)
	mux.HandleFunc("POST /api/v1/agents/{id}/memory-entries", s.handleCreateAgentMemoryEntry)
	mux.HandleFunc("GET /api/v1/agents/{id}/memory-entries/{entryId}", s.handleGetAgentMemoryEntry)
	mux.HandleFunc("PATCH /api/v1/agents/{id}/memory-entries/{entryId}", s.handleUpdateAgentMemoryEntry)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/memory-entries/{entryId}", s.handleDeleteAgentMemoryEntry)
	// Single-agent export — owner-only zip of persona / MEMORY.md /
	// memory_entries / transcript. Bounded by exportZipMaxBytes.
	mux.HandleFunc("GET /api/v1/agents/{id}/export", s.handleExportAgent)
	// persona.md (singleton per agent). Same disk-canonical / DB-as-
	// Web-read pattern as MEMORY.md. Empty body via PUT clears the
	// persona (writePersonaFile removes the file). PATCH /agents/{id}
	// can also update persona via cfg.Persona — this dedicated
	// endpoint adds proper If-Match flow against the agent_persona
	// row's etag (the agents-row etag wouldn't bump on body-only
	// changes).
	mux.HandleFunc("GET /api/v1/agents/{id}/persona", s.handleGetAgentPersona)
	mux.HandleFunc("PUT /api/v1/agents/{id}/persona", s.handlePutAgentPersona)
	// user.md and checkin.md workspace files. GET returns the in-memory
	// default template when the file is absent so the settings UI can
	// show the same body the cron / system-prompt path would run; PUT
	// writes atomically and echoes back the persisted content.
	mux.HandleFunc("GET /api/v1/agents/{id}/user-context", s.handleGetUserContext)
	mux.HandleFunc("PUT /api/v1/agents/{id}/user-context", s.handleSetUserContext)
	mux.HandleFunc("GET /api/v1/agents/{id}/status", s.handleGetAgentStatus)
	mux.HandleFunc("PUT /api/v1/agents/{id}/status", s.handlePutAgentStatus)
	mux.HandleFunc("GET /api/v1/agents/{id}/anchor", s.handleGetAgentAnchor)
	mux.HandleFunc("PUT /api/v1/agents/{id}/anchor", s.handlePutAgentAnchor)
	mux.HandleFunc("GET /api/v1/agents/{id}/checkin-file", s.handleGetCheckinFile)
	mux.HandleFunc("PUT /api/v1/agents/{id}/checkin-file", s.handlePutCheckinFile)
	mux.HandleFunc("POST /api/v1/agents/{id}/avatar/generated", s.handleUploadGeneratedAvatar)
	mux.HandleFunc("POST /api/v1/agents/generate-persona", s.handleGeneratePersona)
	mux.HandleFunc("POST /api/v1/agents/generate-name", s.handleGenerateName)
	mux.HandleFunc("POST /api/v1/agents/generate-avatar", s.handleGenerateAvatar)
	mux.HandleFunc("POST /api/v1/agents/hatch", s.handleHatch)
	mux.HandleFunc("POST /api/v1/agents/hatch-preview", s.handleHatchPreview)
	mux.HandleFunc("POST /api/v1/agents/hatch-sprite", s.handleHatchSprite)
	mux.HandleFunc("POST /api/v1/agents/{id}/hatch-sprite", s.handleAgentHatchSprite)
	mux.HandleFunc("GET /api/v1/agents/preview-avatar", s.handlePreviewAvatar)
	mux.HandleFunc("DELETE /api/v1/agents/preview-avatar", s.handleDiscardPreviewAvatar)
	mux.HandleFunc("GET /api/v1/agents/{id}/credentials", s.handleListCredentials)
	mux.HandleFunc("GET /api/v1/agents/{id}/custom-api-key", s.handleGetCustomAPIKey)
	mux.HandleFunc("PUT /api/v1/agents/{id}/custom-api-key", s.handleSetCustomAPIKey)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/custom-api-key", s.handleDeleteCustomAPIKey)
	mux.HandleFunc("GET /api/v1/agents/{id}/custom-models", s.handleCustomModels)
	mux.HandleFunc("POST /api/v1/agents/{id}/custom-models", s.handleCustomModels)
	mux.HandleFunc("POST /api/v1/agents/{id}/credentials", s.handleAddCredential)
	mux.HandleFunc("PATCH /api/v1/agents/{id}/credentials/{credId}", s.handleUpdateCredential)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/credentials/{credId}", s.handleDeleteCredential)
	mux.HandleFunc("GET /api/v1/agents/{id}/credentials/{credId}/password", s.handleRevealCredentialPassword)
	mux.HandleFunc("GET /api/v1/agents/{id}/credentials/{credId}/totp", s.handleGetTOTPCode)
	mux.HandleFunc("POST /api/v1/agents/{id}/credentials/parse-qr", s.handleParseQR)
	mux.HandleFunc("POST /api/v1/agents/{id}/credentials/parse-uri", s.handleParseOTPURI)
	mux.HandleFunc("GET /api/v1/agents/{id}/active", s.handleGetAgentActive)
	mux.HandleFunc("GET /api/v1/agents/{id}/ws", s.handleAgentWebSocketRouting)

	// Text-to-speech
	mux.HandleFunc("GET /api/v1/tts/capability", s.handleTTSCapability)
	mux.HandleFunc("POST /api/v1/tts/preview", s.handleTTSPreview)
	mux.HandleFunc("GET /api/v1/tts/voices", s.handleTTSVoicesList)
	mux.HandleFunc("POST /api/v1/tts/voices/design", s.handleTTSVoiceDesign)
	mux.HandleFunc("DELETE /api/v1/tts/voices/{voiceId}", s.handleTTSVoiceDelete)
	mux.HandleFunc("POST /api/v1/agents/{id}/tts/synthesize", s.handleTTSSynthesize)
	mux.HandleFunc("GET /api/v1/tts/audio/{file}", s.handleTTSAudio)
	mux.HandleFunc("HEAD /api/v1/tts/audio/{file}", s.handleTTSAudio)

	// Speech-to-text: global provider selection (off / xAI / Gemini) and a
	// short-lived ephemeral token so the browser can open the provider's
	// streaming STT WebSocket directly (owner-only).
	mux.HandleFunc("POST /api/v1/stt/token", s.handleSTTToken)
	mux.HandleFunc("GET /api/v1/stt/config", s.handleGetSTTConfig)
	mux.HandleFunc("PUT /api/v1/stt/config", s.handleSetSTTConfig)

	// Tasks
	mux.HandleFunc("GET /api/v1/agents/{id}/tasks", s.handleListTasks)
	mux.HandleFunc("POST /api/v1/agents/{id}/tasks", s.handleCreateTask)
	mux.HandleFunc("PATCH /api/v1/agents/{id}/tasks/{taskId}", s.handleUpdateTask)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/tasks/{taskId}", s.handleDeleteTask)

	// Background sessions (thread sessions lingering for run_in_background
	// tasks) — self-only; see guides/background-sessions.md.
	mux.HandleFunc("GET /api/v1/agents/{id}/background-sessions", s.handleListBackgroundSessions)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/background-sessions/{key}", s.handleStopBackgroundSession)
	mux.HandleFunc("DELETE /api/v1/agents/{id}/background-sessions/{key}/tasks/{taskId}", s.handleStopBackgroundTask)

	// Session reset (CLI session only, keeps conversation history)
	mux.HandleFunc("POST /api/v1/agents/{id}/reset-session", s.handleResetSession)

	// Manual check-in (fires the periodic check-in prompt on demand)
	mux.HandleFunc("POST /api/v1/agents/{id}/checkin", s.handleCheckin)

	// API keys
	mux.HandleFunc("GET /api/v1/api-keys/{provider}", s.handleGetAPIKey)
	mux.HandleFunc("PUT /api/v1/api-keys/{provider}", s.handleSetAPIKey)
	mux.HandleFunc("DELETE /api/v1/api-keys/{provider}", s.handleDeleteAPIKey)

	// Embedding model setting
	mux.HandleFunc("PUT /api/v1/embedding-model", s.handleSetEmbeddingModel)
	mux.HandleFunc("GET /api/v1/embedding-models", s.handleListEmbeddingModels)

	if s.groupdms != nil {
		mux.HandleFunc("GET /api/v1/groupdms", s.handleListGroupDMs)
		mux.HandleFunc("POST /api/v1/groupdms", s.handleCreateGroupDM)
		mux.HandleFunc("GET /api/v1/groupdms/{id}", s.handleGetGroupDM)
		mux.HandleFunc("PATCH /api/v1/groupdms/{id}", s.handleRenameGroupDM)
		mux.HandleFunc("DELETE /api/v1/groupdms/{id}", s.handleDeleteGroupDM)
		mux.HandleFunc("POST /api/v1/groupdms/{id}/members", s.handleAddGroupMember)
		mux.HandleFunc("PATCH /api/v1/groupdms/{id}/members/{agentId}", s.handleSetGroupMemberSettings)
		mux.HandleFunc("DELETE /api/v1/groupdms/{id}/members/{agentId}", s.handleLeaveGroup)
		mux.HandleFunc("GET /api/v1/groupdms/{id}/messages", s.handleGetGroupMessages)
		mux.HandleFunc("DELETE /api/v1/groupdms/{id}/messages", s.handleClearGroupMessages)
		mux.HandleFunc("POST /api/v1/groupdms/{id}/messages", s.handlePostGroupMessage)
		mux.HandleFunc("POST /api/v1/groupdms/{id}/user-messages", s.handlePostGroupUserMessage)
		mux.HandleFunc("GET /api/v1/groupdms/{id}/unread", s.handleGetGroupUnread)
		mux.HandleFunc("POST /api/v1/groupdms/{id}/read", s.handleMarkGroupRead)
		mux.HandleFunc("GET /api/v1/groupdms/{id}/dead-letters", s.handleGetGroupDeadLetters)
		mux.HandleFunc("POST /api/v1/dms", s.handleFindOrCreateDM)
		mux.HandleFunc("GET /api/v1/agents/{id}/groups", s.handleListAgentGroups)
	}
	if s.threads != nil {
		mux.HandleFunc("GET /api/v1/threads", s.handleListThreads)
		mux.HandleFunc("POST /api/v1/threads", s.handleCreateThread)
		mux.HandleFunc("GET /api/v1/threads/{id}", s.handleGetThread)
		mux.HandleFunc("PATCH /api/v1/threads/{id}", s.handleRenameThread)
		mux.HandleFunc("DELETE /api/v1/threads/{id}", s.handleDeleteThread)
		mux.HandleFunc("GET /api/v1/threads/{id}/messages", s.handleGetThreadMessages)
		mux.HandleFunc("DELETE /api/v1/threads/{id}/messages", s.handleClearThreadMessages)
		mux.HandleFunc("POST /api/v1/threads/{id}/messages", s.handlePostThreadMessage)
		mux.HandleFunc("POST /api/v1/threads/{id}/messages/{msgId}/rewind", s.handleRewindThreadMessage)
		mux.HandleFunc("GET /api/v1/threads/{id}/live", s.handleGetThreadLive)
		mux.HandleFunc("POST /api/v1/threads/{id}/steer", s.handleSteerThread)
		mux.HandleFunc("POST /api/v1/threads/{id}/stop", s.handleStopThreadTurn)
		mux.HandleFunc("GET /api/v1/threads/{id}/unread", s.handleGetThreadUnread)
		mux.HandleFunc("POST /api/v1/threads/{id}/read", s.handleMarkThreadRead)
	}
}

// htmlCacheControl keeps index.html out of the browser's cache altogether.
// no-cache is not enough: going back, or restoring a tab the browser had
// discarded, reuses a stored page without revalidating it. That runs the
// bundle of an older kojo, and the UI then asks for a reload although the
// server was not updated. Every route stores its own copy of the page, so
// reloading one does not fix the others.
const htmlCacheControl = "no-store"

func (s *Server) registerStaticFiles(mux *http.ServeMux, staticFS fs.FS) {
	fileServer := http.FileServer(http.FS(staticFS))
	gzCache := newStaticGzipCache(staticFS)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/" {
			path = "index.html"
		} else {
			path = strings.TrimPrefix(path, "/")
		}

		if _, err := fs.Stat(staticFS, path); err == nil {
			if strings.HasPrefix(r.URL.Path, "/assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else if path == "index.html" {
				w.Header().Set("Cache-Control", htmlCacheControl)
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			if gzCache.serve(w, r, path) {
				return
			}
			fileServer.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", htmlCacheControl)
		if gzCache.serve(w, r, "index.html") {
			return
		}
		r.URL.Path = "/"
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) Serve(ln net.Listener) error {
	s.logger.Info("server started", "addr", ln.Addr().String())
	return s.httpSrv.Serve(ln)
}

func (s *Server) ServeTLS(ln net.Listener, certFile, keyFile string) error {
	s.logger.Info("server started (TLS)", "addr", ln.Addr().String())
	return s.httpSrv.ServeTLS(ln, certFile, keyFile)
}

// ServeAuth serves the agent-facing auth-required listener using the
// supplied resolver. The handler chain is AuthMiddleware (sets
// Principal from Authorization header) → EnforceMiddleware (denies
// non-Owner principals on routes outside the allowlist) → mux.
//
// Intended use: bind to 127.0.0.1 only, expose to local PTY processes
// via $KOJO_API_BASE. For a tsnet listener that ALSO needs to accept
// inter-peer traffic (peer-mode primary listener), use ServeAuthTsnet
// instead — it wires TailnetIdentityMiddleware ahead of AuthMiddleware
// so a paired peer's WhoIs-resolved identity reaches the policy gate
// as RolePeer / RoleOwner. The public listener (Serve) bypasses auth
// and keeps the user UX intact.
func (s *Server) ServeAuth(ln net.Listener, resolver *auth.Resolver) error {
	srv := s.ensureAuthServer(resolver)
	s.logger.Info("auth listener started", "addr", ln.Addr().String())
	return srv.Serve(ln)
}

// ServeAuthTsnet serves the auth-required listener on a tsnet listener
// that also receives inter-peer traffic (peer-mode primary listener).
// Chain order: TailnetIdentityMiddleware → AuthMiddleware →
// EnforceMiddleware → … → mux. PromoteUnknownTailnetToOwner is false
// — only registered peers get a non-Guest principal via WhoIs; unknown
// tailnet callers fall through to AuthMiddleware so an agent on the
// same tailnet (rare) can still present a Bearer. The legacy
// Ed25519-signing path is retired; Tailnet identity (peer_registry
// membership over a tsnet listener) is the sole inter-peer trust
// signal here. The --unsafe escape hatch stamps RoleOwner via
// UnsafeAsHub=true for LAN / docker / CI deployments — peer↔peer
// handlers gate on the source_device_id carried in the request body,
// so Owner skips the equality gates rather than failing on an empty
// PeerID.
func (s *Server) ServeAuthTsnet(ln net.Listener, resolver *auth.Resolver) error {
	srv := s.ensureAuthTsnetServer(resolver)
	s.logger.Info("auth+tsnet listener started", "addr", ln.Addr().String())
	return srv.Serve(ln)
}

// buildAuthHandler returns the shared middleware chain used by the
// auth-required listener. Both ServeAuth (loopback) and
// ServeAuthTsnet (tsnet primary) wrap this same chain — the latter
// adds TailnetIdentityMiddleware on the outside. Order is documented
// inline.
func (s *Server) buildAuthHandler(resolver *auth.Resolver) http.Handler {
	// Auth listener middleware order (innermost first):
	//
	//   mux
	//     ← AgentFencingMiddleware  (refuse agent-runtime mutations
	//       when agent_locks.holder_peer ≠ this peer; §3.7)
	//     ← idempotencyMiddleware   (dedup write retries — sandwiched
	//       AFTER Enforce so a leaked key can't replay another
	//       principal's cached 2xx; OUTSIDE Fencing so a successful
	//       retry doesn't get re-blocked by transient lock state)
	//     ← remoteAgentProxyMiddleware (§3.7: forward requests for
	//       remote agents to the holder peer; proxied requests bypass
	//       local idempotency + fencing since the target runs its own)
	//     ← sessionPeerProxyMiddleware
	//     ← EnforceMiddleware       (route-level allowlist for
	//       non-Owner principals)
	//     ← AuthMiddleware          (sets Principal from Bearer;
	//       skips when an earlier middleware already stamped a
	//       non-Guest principal — that is how a tsnet-stamped
	//       RolePeer reaches Enforce without being clobbered)
	//
	// Fencing's 409 responses stamp X-Kojo-No-Idempotency-Cache so
	// they aren't saved — a retry after the lock comes back must
	// re-check rather than replay the stale 409.
	handler := gzipAPIMiddleware(s.mux)
	if s.peerID != nil && s.agents != nil && s.agents.Store() != nil {
		handler = auth.AgentFencingMiddleware(
			s.agents.Store(), s.peerID.DeviceID, s.logger)(handler)
	}
	handler = s.idempotencyMiddleware(handler)
	handler = s.remoteAgentProxyMiddleware(handler)
	if s.peerID != nil && s.agents != nil && s.agents.Store() != nil {
		handler = s.sessionPeerProxyMiddleware(handler)
	}
	handler = auth.EnforceMiddleware(handler)
	handler = auth.AuthMiddleware(resolver)(handler)
	handler = apiNoStoreDefaultMiddleware(handler)
	return handler
}

func (s *Server) ensureAuthServer(resolver *auth.Resolver) *http.Server {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authSrv != nil {
		return s.authSrv
	}
	// The plain auth listener binds to 127.0.0.1 only. Agents reach
	// it via their X-Kojo-Token / Bearer; that is the auth boundary
	// here. We deliberately do NOT wire TailnetIdentityMiddleware
	// on this listener — same-host tailnet WhoIs would resolve
	// every same-host caller to the local NodeKey and stamp
	// RolePeer / RoleOwner BEFORE AuthMiddleware ever sees the
	// Bearer, silently bypassing the agent-token gate.
	s.authSrv = &http.Server{
		Handler:           s.buildAuthHandler(resolver),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		// Loopback listener, no TLS — the adapter here just keeps
		// net/http's occasional error lines on slog instead of the
		// default logger.
		ErrorLog: httpServerErrorLog(s.logger),
	}
	return s.authSrv
}

func (s *Server) ensureAuthTsnetServer(resolver *auth.Resolver) *http.Server {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authTsnetSrv != nil {
		return s.authTsnetSrv
	}
	var st *store.Store
	if s.agents != nil {
		st = s.agents.Store()
	}
	// Tests can supply the store via pendingSyncDB without spinning
	// up a full agent.Manager; in production this fallback is a
	// no-op because cfg.Store and agents.Store() are the same
	// handle. peer_registry hit / async TouchPeer both need it.
	if st == nil {
		st = s.pendingSyncDB
	}
	handler := s.buildAuthHandler(resolver)
	// Tailnet identity stamps the principal first so a paired peer
	// reaches AuthMiddleware already non-Guest (skip path) and
	// EnforceMiddleware admits the inter-peer surface per
	// policy.AllowNonOwner's RolePeer block. peer_registry hit →
	// RolePeer + sync TouchPeer (production trust signal); miss →
	// Guest, which then falls through to Bearer resolution in
	// AuthMiddleware. PromoteUnknownTailnetToOwner stays false —
	// peer-mode never trusts an unpaired tailnet caller.
	//
	// SelfNodeKeyFunc is deliberately nil here: this listener is
	// the inbound side, never the source of its own requests, so
	// any caller resolving to the local NodeKey is a misconfig and
	// must not be promoted to Owner ahead of the Bearer gate.
	//
	// resolveFn wraps s.resolveNodeKey to additionally short-circuit
	// the self case: peer_registry holds a self-row with the
	// local NodeKey (so other peers can discover and dial us), and
	// the unwrapped resolver would let a request whose WhoIs
	// resolved to that key sail through GetPeerByNodeKey → RolePeer,
	// silently bypassing AuthMiddleware. Returning "" demotes the
	// caller to Guest so the Bearer gate downstream runs — the
	// expected path for any self-originated request to this
	// listener is via the loopback agent-API anyway.
	//
	// Unsafe mode uses UnsafeAsHub=true (RoleOwner stamp) instead
	// of RolePeer. The peer↔peer handlers (handlePeerAgentSync,
	// handlePeerPull, etc.) gate on p.PeerID == source_device_id
	// from the request body; RolePeer with an empty PeerID would
	// fail every such check and break the LAN/CI escape hatch.
	// Stamping Owner skips the equality gates entirely — the
	// operator's "trust the listener boundary" contract.
	resolveFn := func(ctx context.Context, addr string) (string, error) {
		nk, err := s.resolveNodeKey(ctx, addr)
		if err != nil || nk == "" {
			return nk, err
		}
		if self := s.currentSelfNodeKey(); self != "" && nk == self {
			// Treat self as "WhoIs succeeded but caller is not a
			// foreign peer." Empty string + nil err → Guest in
			// the middleware's branch above.
			return "", nil
		}
		return nk, nil
	}
	var selfDeviceID string
	if s.peerID != nil {
		selfDeviceID = s.peerID.DeviceID
	}
	handler = auth.TailnetIdentityMiddleware(auth.TailnetIdentityConfig{
		Resolver:                     resolveFn,
		SelfNodeKeyFunc:              nil,
		Store:                        st,
		PromoteUnknownTailnetToOwner: false,
		Unsafe:                       s.unsafePeer,
		UnsafeAsHub:                  true,
		SelfDeviceID:                 selfDeviceID,
		Logger:                       s.logger,
	})(handler)
	s.authTsnetSrv = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		// Plain-TCP listener today (peer mode borrows the host's
		// tailscaled; no TLS termination here), but keep error lines
		// on slog for consistency with the public listener.
		ErrorLog: httpServerErrorLog(s.logger),
	}
	return s.authTsnetSrv
}

// pendingSyncKey is the (agent_id, op_id) tuple that keys the
// agent-sync stash. Op IDs are caller-minted UUIDs so a late
// drop from an aborted earlier switch can't collide with a
// fresh retry's pending entry.
type pendingSyncKey struct {
	AgentID string
	OpID    string
}

// pendingSyncEntry is the per-op state captured at agent-sync time and updated
// as finalize commits side effects. It is sealed as one value so token,
// delivery-decision, and degraded-transfer metadata survive target restarts
// without separate partially-updated rows.
type pendingSyncEntry struct {
	SourceDeviceID string `json:"source_device_id,omitempty"`
	IncomingFenced bool   `json:"incoming_fenced,omitempty"`
	RawToken       string `json:"raw_token"`
	// ArrivalHandled records that origin continuation admission, a terminal
	// goal-handoff decision, or its legacy fallback has been resolved.
	// ArrivalUncertain records an attempted origin delivery whose outcome cannot
	// be distinguished after a transport loss.
	// Both survive target restart so a later finalize retry never duplicates an
	// earlier arrival decision.
	ArrivalHandled   bool `json:"arrival_handled,omitempty"`
	ArrivalUncertain bool `json:"arrival_uncertain,omitempty"`
	// DegradedFlushes / TransferSkips carry the per-switch loss
	// metadata from the agent-sync payload to the finalize step,
	// where they feed the arrival prompt's caveat block.
	DegradedFlushes []string                   `json:"degraded_flushes,omitempty"`
	TransferSkips   []agent.SkippedSessionFile `json:"transfer_skips,omitempty"`
}

// pendingAgentSyncNamespace + pendingAgentSyncKey persist
// pendingAgentSyncs entries into kv so the raw agent token
// survives a daemon restart between agent-sync and finalize.
// Reuses the "handoff" namespace shared with released/<id>
// and arrived/<id> markers so all device-switch artefacts
// live under one prefix.
const pendingAgentSyncNamespace = "handoff"

func pendingAgentSyncKey(agentID, opID string) string {
	return "pending/" + agentID + "/" + opID
}

// pendingAgentSyncAAD binds a sealed entry to its (agentID,
// opID) pair so a row swapped onto a different key fails the
// open. Stable string form; the colon delimiter never appears
// in agent_id (UUID-shaped) or op_id (UUID-shaped).
func pendingAgentSyncAAD(agentID, opID string) []byte {
	return []byte("kojo:pending-agent-sync:" + agentID + ":" + opID)
}

// sealPendingSync envelope-encrypts an entry for kv storage.
// Returns (nil, nil) when no KEK was configured — callers
// treat that as "skip kv persistence; in-memory only."
func (s *Server) sealPendingSync(agentID, opID string, entry pendingSyncEntry) ([]byte, error) {
	if len(s.pendingSyncKEK) == 0 {
		return nil, nil
	}
	plain, err := json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("sealPendingSync: marshal: %w", err)
	}
	sealed, err := secretcrypto.Seal(s.pendingSyncKEK, plain, pendingAgentSyncAAD(agentID, opID))
	if err != nil {
		return nil, fmt.Errorf("sealPendingSync: seal: %w", err)
	}
	return sealed, nil
}

// openPendingSync decrypts a previously sealed entry. AAD
// binding catches a row read under the wrong (agentID, opID)
// pair as a decryption failure.
func (s *Server) openPendingSync(agentID, opID string, sealed []byte) (pendingSyncEntry, error) {
	if len(s.pendingSyncKEK) == 0 {
		return pendingSyncEntry{}, errors.New("openPendingSync: no KEK configured")
	}
	plain, err := secretcrypto.Open(s.pendingSyncKEK, sealed, pendingAgentSyncAAD(agentID, opID))
	if err != nil {
		return pendingSyncEntry{}, fmt.Errorf("openPendingSync: open: %w", err)
	}
	var entry pendingSyncEntry
	if err := json.Unmarshal(plain, &entry); err != nil {
		return pendingSyncEntry{}, fmt.Errorf("openPendingSync: unmarshal: %w", err)
	}
	return entry, nil
}

// pendingSyncStore returns the kv handle used by the
// persistence path. New() populates pendingSyncDB from
// cfg.Store; nil means "no kv configured", which is the
// in-memory-only fallback.
func (s *Server) pendingSyncStore() *store.Store {
	return s.pendingSyncDB
}

// recordPendingAgentSync stashes the per-op state until the
// matching finalize / drop arrives. Writes the kv row FIRST
// (so a finalize that arrives mid-write either sees the full
// sealed entry or no entry at all), then the in-memory cache.
// Refuses an op_id collision (same agent_id + same op_id) by
// overwriting — a retry of the same sync is idempotent.
//
// Returns an error when kv persistence is configured but the
// write fails; the caller surfaces that as 500 so the
// orchestrator retries. In-memory-only fallback (no KEK or no
// store) never errors here.
func (s *Server) recordPendingAgentSync(ctx context.Context, agentID, opID string, entry pendingSyncEntry) error {
	if st := s.pendingSyncStore(); st != nil && len(s.pendingSyncKEK) > 0 {
		sealed, err := s.sealPendingSync(agentID, opID, entry)
		if err != nil {
			return err
		}
		if _, err := st.PutKV(ctx, &store.KVRecord{
			Namespace:      pendingAgentSyncNamespace,
			Key:            pendingAgentSyncKey(agentID, opID),
			ValueEncrypted: sealed,
			Type:           store.KVTypeBinary,
			Scope:          store.KVScopeMachine,
			Secret:         true,
		}, store.KVPutOptions{}); err != nil {
			return fmt.Errorf("recordPendingAgentSync: put kv: %w", err)
		}
	}
	s.pendingTokensMu.Lock()
	if s.pendingAgentSyncs == nil {
		s.pendingAgentSyncs = make(map[pendingSyncKey]pendingSyncEntry)
	}
	s.pendingAgentSyncs[pendingSyncKey{AgentID: agentID, OpID: opID}] = entry
	s.pendingTokensMu.Unlock()
	return nil
}

// updatePendingAgentSyncAfterSideEffect checkpoints an idempotency decision
// made after the pending row was created. Unlike initial record, the in-memory
// cache is updated even if durable persistence fails: the side effect already
// happened, so same-process retries must not replay it. The error still keeps
// finalize from reporting success and surfaces the durability failure.
func (s *Server) updatePendingAgentSyncAfterSideEffect(ctx context.Context, agentID, opID string, entry pendingSyncEntry) error {
	var persistErr error
	if st := s.pendingSyncStore(); st != nil && len(s.pendingSyncKEK) > 0 {
		sealed, err := s.sealPendingSync(agentID, opID, entry)
		if err != nil {
			persistErr = err
		} else if _, err := st.PutKV(ctx, &store.KVRecord{
			Namespace:      pendingAgentSyncNamespace,
			Key:            pendingAgentSyncKey(agentID, opID),
			ValueEncrypted: sealed,
			Type:           store.KVTypeBinary,
			Scope:          store.KVScopeMachine,
			Secret:         true,
		}, store.KVPutOptions{}); err != nil {
			persistErr = fmt.Errorf("updatePendingAgentSyncAfterSideEffect: put kv: %w", err)
		}
	}
	s.pendingTokensMu.Lock()
	if s.pendingAgentSyncs == nil {
		s.pendingAgentSyncs = make(map[pendingSyncKey]pendingSyncEntry)
	}
	s.pendingAgentSyncs[pendingSyncKey{AgentID: agentID, OpID: opID}] = entry
	s.pendingTokensMu.Unlock()
	return persistErr
}

// consumePendingAgentSync returns the stashed entry for the
// (agent_id, op_id) pair WITHOUT removing it. The finalize
// handler reads it, applies side effects, and only commits the
// delete after the hook succeeds — that way a transient adopt
// failure surfaces as a retryable error rather than leaking the
// raw permanently.
//
// Lookup order: in-memory cache → kv (decrypts on hit and
// repopulates the cache). A daemon restart between agent-sync
// and finalize empties the cache; kv carries the entry across.
// Returns (entry, true, nil) on hit, (zero, false, nil) on miss,
// (zero, false, err) on a kv read or decrypt failure.
func (s *Server) consumePendingAgentSync(ctx context.Context, agentID, opID string) (pendingSyncEntry, bool, error) {
	s.pendingTokensMu.Lock()
	if entry, ok := s.pendingAgentSyncs[pendingSyncKey{AgentID: agentID, OpID: opID}]; ok {
		s.pendingTokensMu.Unlock()
		return entry, true, nil
	}
	s.pendingTokensMu.Unlock()
	st := s.pendingSyncStore()
	if st == nil || len(s.pendingSyncKEK) == 0 {
		return pendingSyncEntry{}, false, nil
	}
	rec, err := st.GetKV(ctx, pendingAgentSyncNamespace, pendingAgentSyncKey(agentID, opID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return pendingSyncEntry{}, false, nil
		}
		return pendingSyncEntry{}, false, fmt.Errorf("consumePendingAgentSync: get kv: %w", err)
	}
	if !rec.Secret || len(rec.ValueEncrypted) == 0 {
		return pendingSyncEntry{}, false, errors.New("consumePendingAgentSync: kv row not encrypted (db hand-edited?)")
	}
	// Defensive shape check — writes always set binary + machine.
	// A row with a different type or scope is corruption or a
	// hand-edit; refuse rather than silently decrypt. AAD already
	// catches a value swapped onto the wrong key, so the only
	// failure mode this guards against is a future bug landing a
	// mismatched record under the same key.
	if rec.Type != store.KVTypeBinary || rec.Scope != store.KVScopeMachine {
		return pendingSyncEntry{}, false, fmt.Errorf(
			"consumePendingAgentSync: kv row shape mismatch (type=%q scope=%q, want binary/machine)",
			rec.Type, rec.Scope)
	}
	entry, err := s.openPendingSync(agentID, opID, rec.ValueEncrypted)
	if err != nil {
		return pendingSyncEntry{}, false, err
	}
	s.pendingTokensMu.Lock()
	if s.pendingAgentSyncs == nil {
		s.pendingAgentSyncs = make(map[pendingSyncKey]pendingSyncEntry)
	}
	s.pendingAgentSyncs[pendingSyncKey{AgentID: agentID, OpID: opID}] = entry
	s.pendingTokensMu.Unlock()
	return entry, true, nil
}

// commitPendingAgentSync removes a stashed entry after the
// finalize hook succeeds. Deletes the kv row FIRST so a
// repeated finalize after a crash between cache-clear and
// kv-delete still surfaces the row, and then drops the
// in-memory cache. A kv delete failure returns an error so
// the caller can retry — leaving a stale kv row would let a
// later boot's consume hand the raw token back out.
func (s *Server) commitPendingAgentSync(ctx context.Context, agentID, opID string) error {
	if st := s.pendingSyncStore(); st != nil && len(s.pendingSyncKEK) > 0 {
		if err := st.DeleteKV(ctx, pendingAgentSyncNamespace, pendingAgentSyncKey(agentID, opID), ""); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("commitPendingAgentSync: delete kv: %w", err)
			}
		}
	}
	s.pendingTokensMu.Lock()
	delete(s.pendingAgentSyncs, pendingSyncKey{AgentID: agentID, OpID: opID})
	s.pendingTokensMu.Unlock()
	return nil
}

// dropPendingAgentSync clears a stashed entry without
// finalizing. Used by the orchestrator's abort path. Same
// kv-first ordering as commit; a kv delete failure returns an
// error so the orchestrator retries instead of leaving a
// stranded entry that consume could later resurrect.
func (s *Server) dropPendingAgentSync(ctx context.Context, agentID, opID string) error {
	return s.commitPendingAgentSync(ctx, agentID, opID)
}

// SetOnAgentSynced installs the post-agent-sync hook that
// handlePeerAgentSync invokes after a successful row write. The
// hook MUST be set on the target peer before it can receive a
// §3.7 device-switch agent-sync payload — without it, the synced
// rows land in kojo.db but no one tells the agent_lock guard or
// the in-memory agent.Manager that a new agent has arrived.
//
// Threadsafe wrt the handler: handlePeerAgentSync reads the field
// after the Server's mux has been built, by which point New() has
// long returned and any cmd/kojo/main.go wiring is in place. We
// don't bother with a mutex — the field is set exactly once at
// boot and never mutated under load.
func (s *Server) SetOnAgentSynced(fn func(ctx context.Context, agentID string) error) {
	s.onAgentSynced = fn
}

// SetNodeKeyResolver wires (or rewires) the tsnet WhoIs resolver.
// cmd/kojo calls this AFTER tsnet.Server.LocalClient is available
// (Hub) or once the OS tailscaled handshake completes (--peer).
// Passing nil clears the resolver — every caller becomes Guest
// unless Unsafe is set, which is the safe default on --local /
// --dev where no tsnet boundary exists.
func (s *Server) SetNodeKeyResolver(fn func(ctx context.Context, remoteAddr string) (string, error)) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	s.nodeKeyResolver = fn
}

// SetSelfNodeKey records the local kojo's own NodeKey so the tsnet
// identity middleware can promote requests from the same host to
// RoleOwner. Same wiring contract as SetNodeKeyResolver.
func (s *Server) SetSelfNodeKey(nk string) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	s.selfNodeKey = nk
}

// resolveNodeKey is the late-bound resolver closure the tsnet
// identity middleware calls per-request. Returns
// ("", auth.ErrNodeKeyResolverNotReady) when no resolver is wired
// yet (startup race between http listener and SetNodeKeyResolver).
// The middleware treats that sentinel as "stay Guest, do not apply
// Hub-mode Owner-fallback" so an unidentified caller in the wiring
// window never gains Owner-by-default.
func (s *Server) resolveNodeKey(ctx context.Context, remoteAddr string) (string, error) {
	s.identityMu.RLock()
	fn := s.nodeKeyResolver
	s.identityMu.RUnlock()
	if fn == nil {
		return "", auth.ErrNodeKeyResolverNotReady
	}
	return fn(ctx, remoteAddr)
}

// currentSelfNodeKey is the late-bound accessor for the self
// NodeKey used by the tsnet identity middleware.
func (s *Server) currentSelfNodeKey() string {
	s.identityMu.RLock()
	defer s.identityMu.RUnlock()
	return s.selfNodeKey
}

// SetOnAgentSyncFinalized installs the post-complete hook that
// the orchestrator's /api/v1/peers/agent-sync/finalize endpoint
// invokes. See onAgentSyncFinalized for the contract.
func (s *Server) SetOnAgentSyncFinalized(fn func(ctx context.Context, agentID, rawToken, allowedProxy, opID string) (bool, error)) {
	s.onAgentSyncFinalized = fn
}

// onAgentReleasedAsSource is fired by the §3.7 switch_device
// handler after a successful complete + finalize. The hook
// drops the agent from this peer's AgentLockGuard.desired set
// so target's lease expiry doesn't trigger a re-Acquire from
// this peer (which would steal the lock back with stale state).
// Set via SetOnAgentReleasedAsSource.
func (s *Server) SetOnAgentReleasedAsSource(fn func(ctx context.Context, agentID string)) {
	s.onAgentReleasedAsSource = fn
}

// SetOnAgentForceReclaimed installs the operator-driven force-
// reclaim hook. See onAgentForceReclaimed for the contract.
func (s *Server) SetOnAgentForceReclaimed(fn func(ctx context.Context, agentID string)) {
	s.onAgentForceReclaimed = fn
}

// SetOnLocalAgentActivated installs the local lifecycle hook used
// when an agent becomes active on this daemon outside the peer-sync
// finalize path (create / fork / unarchive).
func (s *Server) SetOnLocalAgentActivated(fn func(ctx context.Context, agentID string)) {
	s.onLocalAgentActivated = fn
}

// SetOnLocalAgentDeactivated installs the local lifecycle hook used
// when an agent stops being active on this daemon via archive/delete.
func (s *Server) SetOnLocalAgentDeactivated(fn func(ctx context.Context, agentID string)) {
	s.onLocalAgentDeactivated = fn
}

// SetOnAgentRuntimePurged installs the inter-peer state-probe
// self-heal hook. See onAgentRuntimePurged for the contract.
func (s *Server) SetOnAgentRuntimePurged(fn func(ctx context.Context, agentID string)) {
	s.onAgentRuntimePurged = fn
}

func (s *Server) Handler() http.Handler {
	return s.httpSrv.Handler
}

func (s *Server) SetTLSConfig(tlsCfg *tls.Config) {
	s.httpSrv.TLSConfig = tlsCfg
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s.agents != nil {
		s.agents.PreserveNativeGoalsOnShutdown()
	}
	s.logger.Info("shutting down...")

	// The extension events streams stay open for as long as the package
	// runs, so the drain below would wait out its whole deadline on
	// them. End them first; the packages themselves are stopped after
	// the drain.
	s.extensionEvents.shutdown()
	s.shutdownExternal(ctx)

	// Drain HTTP listeners first so no new requests can land while the
	// rest of the system tears down. Otherwise an in-flight agent chat
	// could be cancelled mid-stream by agents.Shutdown() and surface a
	// confusing partial response to the user. Errors from each listener
	// are logged independently so a timeout on the auth listener cannot
	// hide a problem on the public listener.
	if s.authSrv != nil {
		if err := s.authSrv.Shutdown(ctx); err != nil {
			s.logger.Warn("auth listener shutdown error", "err", err)
		}
	}
	if s.authTsnetSrv != nil {
		if err := s.authTsnetSrv.Shutdown(ctx); err != nil {
			s.logger.Warn("auth+tsnet listener shutdown error", "err", err)
		}
	}
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		s.logger.Warn("public listener shutdown error", "err", err)
	}

	// Now stop background producers / hubs. Extension services go
	// first: they are ordinary API clients, and letting them keep
	// calling a half-torn-down daemon only produces noise in the log.
	s.stopExtensionServices()

	// Stop the mirror refresher BEFORE agents.Shutdown() so an in-flight
	// sweep isn't writing to the store while the DB closes. Closing
	// mirrorRefreshDone also cancels the sweep's fetch context, so this
	// wait is short (bounded by ctx as a backstop).
	if s.mirrorRefreshDone != nil {
		select {
		case <-s.mirrorRefreshDone:
		default:
			close(s.mirrorRefreshDone)
		}
		if s.mirrorRefreshStopped != nil {
			select {
			case <-s.mirrorRefreshStopped:
			case <-ctx.Done():
			}
		}
	}
	// Stop the queue-and-forward drain scheduler BEFORE agents.Shutdown()
	// for the same reason as the mirror refresher: an in-flight drain
	// pass writes to the store (and injects local Chat turns).
	s.handoffDrainMu.Lock()
	s.handoffDrainStopping = true
	if s.handoffDrainTimer != nil {
		s.handoffDrainTimer.Stop()
		s.handoffDrainTimer = nil
	}
	// Abort the in-flight pass promptly (cancels holder dials and
	// store reads) instead of waiting for it to run to completion.
	if s.handoffDrainCancel != nil {
		s.handoffDrainCancel()
	}
	var drainStopped chan struct{}
	if s.handoffDrainRunning {
		if s.handoffDrainStopped == nil {
			s.handoffDrainStopped = make(chan struct{})
		}
		drainStopped = s.handoffDrainStopped
	}
	s.handoffDrainMu.Unlock()
	if drainStopped != nil {
		select {
		case <-drainStopped:
		case <-ctx.Done():
		}
	}
	if s.sessions != nil {
		s.sessions.StopAll()
		s.sessions.SaveAll()
	}
	if s.agents != nil {
		s.agents.Shutdown()
	}
	// Close the event bus AFTER HTTP listeners have drained so any
	// in-flight WebSocket handler exits cleanly via its subscriber's
	// channel-close signal rather than getting torn down with the
	// connection.
	if s.events != nil {
		s.events.Close()
	}
	cleanupUploads()
	if s.thumbPurgeDone != nil {
		// Signal the thumbnail purger to exit. Close is idempotent under a
		// sync.Once-style guard but Shutdown is only meant to be called
		// once; protect against double-close just in case.
		select {
		case <-s.thumbPurgeDone:
		default:
			close(s.thumbPurgeDone)
		}
	}
	if s.ttsSweepDone != nil {
		select {
		case <-s.ttsSweepDone:
		default:
			close(s.ttsSweepDone)
		}
	}
	if s.chunkedSyncSweepDone != nil {
		select {
		case <-s.chunkedSyncSweepDone:
		default:
			close(s.chunkedSyncSweepDone)
		}
	}
	return nil
}

// --- Helpers ---

func writeJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The status line and headers are already committed, so the
		// only recourse for a mid-body encode/write failure (client
		// hang-up, broken pipe) is to surface it in the logs. The
		// wire response stays exactly as before on the success path.
		slog.Default().Error("writeJSONResponse: encode failed", "status", status, "err", err)
	}
}

// requireAgentStore enforces the shared "agent store must be wired in"
// precondition. On a missing manager/store it writes 503 with msg (the
// per-site wording is kept via the parameter so no call site's error
// body changes) and returns ok=false; callers must return immediately.
// On success it hands back the live store so the caller can skip a
// redundant s.agents.Store() lookup.
func (s *Server) requireAgentStore(w http.ResponseWriter, msg string) (*store.Store, bool) {
	if s.agents == nil || s.agents.Store() == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", msg)
		return nil, false
	}
	return s.agents.Store(), true
}

// copyResponseHeaders echoes the named headers from an upstream proxy
// response (src) onto the client-facing response (dst), skipping any
// that are empty on the source. Callers pass the per-endpoint header
// allow-list so each surface keeps its exact set.
func copyResponseHeaders(dst, src http.Header, keys ...string) {
	for _, k := range keys {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
}

// readCappedJSON reads r.Body under a MaxBytesReader(capBytes) and
// unmarshals it into dst. On an over-cap body it writes 413 with
// tooLargeMsg; on any other read error it writes 400 "invalid request
// body"; on a JSON parse failure it writes 400 with invalidJSONMsg.
// MaxBytesReader (not io.LimitReader) is used so an oversized upload
// fails loudly at 413 instead of silently truncating to a valid JSON
// prefix. Returns true only when dst was populated; on false the
// caller must return without writing further.
func readCappedJSON(w http.ResponseWriter, r *http.Request, capBytes int64, tooLargeMsg, invalidJSONMsg string, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, capBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", tooLargeMsg)
			return false
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return false
	}
	if err := json.Unmarshal(body, dst); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", invalidJSONMsg)
		return false
	}
	return true
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSONResponse(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

// truncateUTF8 returns s clipped so the resulting string never exceeds
// maxBytes bytes. If truncation is needed an ellipsis ("...") is appended,
// and the cut is rolled back to a UTF-8 rune boundary so no multi-byte
// sequence is split. maxBytes <= 0 returns "".
// pushPayloadBudget bounds a marshalled web-push payload. notify.Manager
// encrypts into a 2048-byte record (16-byte tag, 86-byte header, 1-byte
// delimiter), leaving ~1945 plaintext bytes; keep a margin below that.
const pushPayloadBudget = 1800

// fitPushPayload marshals a push payload, shrinking "preview" (then
// "threadName") when JSON escaping (`<` → `\u003c`, control characters)
// inflates the byte-capped fields past pushPayloadBudget. Without this an
// over-budget payload fails to encrypt and the push is silently dropped.
func fitPushPayload(fields map[string]any) []byte {
	payload, _ := json.Marshal(fields)
	for _, key := range []string{"preview", "threadName"} {
		for len(payload) > pushPayloadBudget {
			v, _ := fields[key].(string)
			if v == "" {
				break
			}
			fields[key] = truncateUTF8(v, len(v)/2)
			payload, _ = json.Marshal(fields)
		}
	}
	return payload
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		// no room for the ellipsis: return a hard byte-aligned slice
		cut := maxBytes
		for cut > 0 && (s[cut]&0xC0) == 0x80 {
			cut--
		}
		return s[:cut]
	}
	cut := maxBytes - len(ellipsis)
	// walk back over UTF-8 continuation bytes (10xxxxxx) so we land on a
	// rune boundary
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + ellipsis
}
