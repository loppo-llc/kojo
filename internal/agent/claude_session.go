package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// persistentSessionsEnabled reports whether the Phase-3 persistent claude
// session pool is active. Enabled by default; set KOJO_PERSISTENT_SESSIONS=0
// to fall back to the per-turn spawn model.
func persistentSessionsEnabled() bool {
	return os.Getenv("KOJO_PERSISTENT_SESSIONS") != "0"
}

// sessionIdleTimeout is how long a persistent process may sit with no turn
// activity before its stdin is closed and it exits. The next turn respawns
// transparently with --resume.
const sessionIdleTimeout = 30 * time.Minute

type sessionState int

const (
	sessIdle sessionState = iota
	sessInTurn
	sessDead
)

// claudeSession owns one live `claude` CLI process for an agent's main chat,
// kept alive across turns (--input-format stream-json). A single readLoop
// goroutine parses the process stdout and demuxes turns: events during an
// active solicited turn stream to that turn's channel; events that arrive
// while idle form an unsolicited turn (a background subagent notification)
// which is persisted + broadcast via the Manager's background-turn handler.
type claudeSession struct {
	b           *ClaudeBackend
	agentID     string
	dir         string
	logger      *slog.Logger
	fingerprint string

	// procCtx governs the process lifetime and is independent of any turn's
	// context — aborting a turn must not kill the shared process.
	procCtx    context.Context
	procCancel context.CancelFunc
	cmd        *exec.Cmd
	stdinW     *claudeStdinWriter
	// cleanupSystemPrompt removes the --system-prompt-file backing this
	// process. Called from onEOF once cmd.Wait has returned.
	cleanupSystemPrompt func()
	stderr              *bytes.Buffer
	// qstate answers interactive AskUserQuestion control_requests. Shared
	// across turns on this process (requestIDs are unique per prompt).
	qstate *claudeQuestionState

	// tailer surfaces background-subagent (Task run_in_background) output that
	// outlives the spawning turn. Owned by this session; its poll loop is tied
	// to procCtx so it stops when the process exits (no goroutine leak). nil
	// when no subagent-activity handler is registered.
	tailer *subagentTailer

	mu           sync.Mutex
	state        sessionState
	sessionID    string // authoritative, from result events
	lastActivity time.Time
	reapTimer    *time.Timer
	prevUsage    Usage // cumulative modelUsage totals seen so far (for per-turn delta)

	// current turn (guarded by mu)
	acc           *turnAccumulator
	turnSink      chan ChatEvent  // events for the active turn
	turnCtx       context.Context // solicited turn's context (Background for unsolicited)
	unsolicited   bool            // true when the active turn is a background notification
	turnCanAnswer bool            // true when a user can answer AskUserQuestion this turn
	turnAutomated bool            // true when the active turn is automated (question held with a timeout)
	turnAborted   bool            // true when Kojo intentionally interrupted this turn
	turnDone      chan struct{}   // closed when the active turn's result is delivered
	// turnSteer gates steer writes to the current turn. Overwritten each
	// startTurn and marked over at the turn's result boundary so a steer that
	// races the turn end returns ErrAgentNotBusy instead of injecting into a
	// pipe the CLI stopped reading (see claudeTurnSteer).
	turnSteer *claudeTurnSteer

	// Queued-steer reaper (guarded by mu). Interrupting a steered turn does
	// NOT discard the steer user-lines already queued on the CLI's stdin
	// (verified against claude 2.1.205: the interrupt control_response
	// reports still_queued:[] regardless, and the CLI auto-starts a fresh
	// turn per queued line ~1s after the aborted turn's result). Those
	// auto-turns open as unsolicited turns here, which have no abort
	// wiring — so a stop during a steered turn would "stop" for an instant
	// and then visibly resume, unkillable from the UI. The abort watcher
	// arms this counter with the aborted turn's steer write count; each
	// unsolicited turn opened before the deadline is interrupted on open.
	// A solicited startTurn disarms it (the user re-engaged; killing their
	// new turn would be worse than letting a stale steer reply through).
	killQueuedSteerTurns int
	killQueuedSteerUntil time.Time

	// poolKey is this session's key in ClaudeBackend.sessions: the agent ID
	// for the main chat, keyedPoolKey(agentID, sessionKey) for keyed ones.
	poolKey string
	// keyed marks a per-conversation (Slack thread) lingering session. Its
	// process survives a turn's result only while background tasks are
	// pending (see claude_keyed_session.go). sessionKey is fixed for the
	// process lifetime.
	keyed         bool
	sessionKey    string
	keyedConfigFP string

	// Keyed-session linger state (guarded by mu).
	pendingTasks int         // latest background_tasks_changed count (REPLACE semantics)
	lingerTimer  *time.Timer // linger cap since the latest turn with tasks pending; non-nil once lingered
	lingerGen    uint64      // bumped on every cap re-arm/stop; stale callbacks no-op
	lingerBase   time.Time   // latest keyed turn end: the cap counts from here
	lingerArmed  bool        // a linger cap timer is running (not yet fired/stopped)
	graceGen     uint64      // bumped on every grace stop/re-arm; stale callbacks no-op
	graceTimer   *time.Timer // idle grace after pending drops to 0
	closing      bool        // close initiated; a new turn must wait + respawn
	closeReason  string      // why the keyed session was closed (for the abandoned notice)
	procAborted  bool        // the solicited keyed turn's interrupt went unanswered and the process was killed
	// lingerSlot: this session holds one of the agent's linger slots
	// (ClaudeBackend.lingerSlots) because it outlived a turn with tasks
	// pending. lingerSince is when the slot was taken.
	lingerSlot  bool
	lingerSince time.Time
	// pendingAtClose is the pending task count when the close was claimed
	// (reported as abandoned even if the CLI clears its list while exiting).
	pendingAtClose int
	// surface is the response surface bound to this keyed session (nil: the
	// Manager resolves the agent-wide handler). surfaceMu is a leaf lock so
	// it can be read with or without mu held; surfaceDone is set at exit so
	// a late bind releases immediately instead of leaking a reference.
	surfaceMu   sync.Mutex
	surface     KeyedSessionSurface
	surfaceDone bool
	// tasks is the latest background_tasks_changed snapshot; taskSeen maps
	// each of its tasks to its start time (background-session API).
	tasks    []claudeBackgroundTask
	taskSeen map[string]time.Time
	// taskLife tracks every task the CLI reported (task_started or a
	// snapshot) until its task_notification: the start time, and whether it
	// ran in the background (guarded by mu).
	taskLife map[string]taskLifeEntry
	// stopRequested holds the task ids already sent a stop_task (their stop
	// notice is posted), pruned to the live snapshot: they are neither
	// stopped twice nor reported again as abandoned. stopAllAtTurnEnd: a
	// `!stop all` hit a running turn, so at its result any task not covered
	// by that stop (spawned after its snapshot) is killed too (guarded by mu).
	stopRequested    map[string]struct{}
	stopAllAtTurnEnd bool
	// notificationNext: a background task's task_notification arrived while
	// idle, so the next unsolicited turn is the CLI's notification turn for
	// it — never a queued steer line — and the queued-steer reaper must
	// spare it (guarded by mu).
	notificationNext bool
}

// taskLifeEntry is one taskLife record.
type taskLifeEntry struct {
	startedAt    time.Time
	backgrounded bool
}

// claudeInterruptEscalation is how long a stopped turn may take to answer the
// interrupt before the process is killed (test seam).
var claudeInterruptEscalation = 10 * time.Second

// sessionSend delivers e to the turn sink, but never blocks the shared
// readLoop indefinitely: it aborts if the turn context is cancelled or a
// generous ceiling elapses (a wedged consumer). Returns false if the send did
// not complete.
func sessionSend(ctx context.Context, sink chan<- ChatEvent, e ChatEvent) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	// Prefer a free buffer slot over an already-cancelled ctx: select picks
	// randomly among ready cases, which would otherwise drop a terminal event
	// a live consumer can still read.
	select {
	case sink <- e:
		return true
	default:
	}
	t := time.NewTimer(60 * time.Second)
	defer t.Stop()
	select {
	case sink <- e:
		return true
	case <-ctx.Done():
		return false
	case <-t.C:
		return false
	}
}

// fingerprintArgs derives a spawn fingerprint from the CLI args, excluding the
// session-resumption flag (--resume/--session-id) whose value/kind may flip
// between turns (a fresh session file becomes resumable after turn 1) without
// meaning the process must be respawned. A mismatch (model/effort/system
// prompt/MCP change) forces a graceful close + respawn.
func fingerprintArgs(args []string) string {
	h := sha256.New()
	skip := false
	for _, a := range args {
		if skip {
			skip = false
			continue
		}
		if a == "--resume" || a == "--session-id" {
			skip = true
			continue
		}
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// chatViaSession runs one main-chat turn on a persistent process, spawning or
// reusing one as needed. It returns the per-turn event channel with the same
// contract as ClaudeBackend.Chat (streams text/thinking/tool events, ends
// with a single "done" or "error"). ctx is the turn context: its cancellation
// interrupts the running turn (via the CLI interrupt control protocol) without
// killing the shared process.
func (b *ClaudeBackend) chatViaSession(ctx context.Context, agent *Agent, userMessage, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
	dir := agentDir(agent.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := ensureClaudeProjectDir(dir); err != nil {
		return nil, fmt.Errorf("prepare claude project dir: %w", err)
	}
	inv := b.buildClaudeInvocation(agent, systemPrompt, dir, opts.OneShot, opts.MCPServers, opts.AutomatedTrigger, opts.SessionKey)
	args := inv.args
	fp := fingerprintArgs(args)

	b.sessMu.Lock()
	sess := b.sessions[agent.ID]
	// A live process must not be reused across a context-threshold reset —
	// it still holds the full in-memory context the reset meant to drop.
	// A merely-missing JSONL (bootstrapRecentContext without sessionWasReset)
	// is NOT a respawn reason: under the persistent model the conversation
	// context lives in the process, and the CLI may not have flushed a
	// session file yet.
	if sess != nil && (!sess.healthy(fp) || inv.sessionWasReset) {
		b.logger.Debug("claude session respawn",
			"agent", agent.ID,
			"fpMatch", sess.fingerprint == fp,
			"reset", inv.sessionWasReset,
			"state", sess.stateSnapshot())
		sess.close()
		delete(b.sessions, agent.ID)
		// Wait (bounded) for the old process to actually release the
		// session before spawning a new one with the same deterministic
		// session id — otherwise the CLI rejects the spawn with
		// "Session ID already in use".
		waitSess := sess
		wasReset := inv.sessionWasReset
		b.sessMu.Unlock()
		waitSess.awaitDead(5 * time.Second)
		// In the reset case the dying process may have flushed/regenerated its
		// session JSONL on exit. If we rebuilt now the file would exist again,
		// flipping the invocation back to --resume and silently undoing the
		// reset (the fresh process would inherit the very context the reset
		// meant to drop). Delete it again — only in the reset case — so the
		// rebuild chooses --session-id and starts genuinely fresh.
		if wasReset {
			removeClaudeSession(agent.ID, opts.SessionKey)
		}
		inv = b.buildClaudeInvocation(agent, systemPrompt, dir, opts.OneShot, opts.MCPServers, opts.AutomatedTrigger, opts.SessionKey)
		args = inv.args
		fp = fingerprintArgs(args)
		b.sessMu.Lock()
		// Re-check: another goroutine may have spawned meanwhile.
		sess = b.sessions[agent.ID]
	}
	spawned := false
	if sess == nil {
		var err error
		sess, err = b.spawnSession(agent.ID, dir, fp, args, nil)
		if err != nil {
			b.sessMu.Unlock()
			return nil, err
		}
		b.sessions[agent.ID] = sess
		spawned = true
	}
	b.sessMu.Unlock()

	// In-use recovery — done OUTSIDE the global sessMu so the up-to-700ms
	// probe (and 3s awaitDead on the rare recovery) never stalls other agents'
	// session operations. A kill -9'd predecessor leaves its JSONL in an
	// unclean state that claude rejects as "Session ID already in use" for a
	// multi-minute grace window; detect that fast early death, drop the stale
	// session file, and respawn once with a fresh --session-id (recent-context
	// bootstrap recovers continuity). Only a process we just spawned can hit
	// this — a reused live session is already past startup.
	if spawned && b.sessionDiedInUse(sess, 700*time.Millisecond) {
		b.logger.Warn("claude session id in use on spawn; resetting session file + respawning", "agent", agent.ID)
		sess.close()
		sess.awaitDead(3 * time.Second)
		// Hold sessMu across the slot check, the session-file reset, and the
		// respawn: a concurrently registered live session must be adopted
		// BEFORE the reset (deleting its JSONL from under it would corrupt
		// its resume state), and the slot stays reserved until our new
		// process is registered. spawnSession is cmd.Start-fast, so the
		// global lock hold is short.
		b.sessMu.Lock()
		if cur := b.sessions[agent.ID]; cur != nil && cur != sess {
			// Another goroutine registered a live session meanwhile — use
			// theirs and skip the reset entirely. That session already
			// carries its own context, so this turn no longer bootstraps.
			b.sessMu.Unlock()
			sess = cur
			spawned = false
		} else {
			resetClaudeSessionFiles(agent.ID, opts.SessionKey, b.logger)
			inv = b.buildClaudeInvocation(agent, systemPrompt, dir, opts.OneShot, opts.MCPServers, opts.AutomatedTrigger, opts.SessionKey)
			args = inv.args
			fp = fingerprintArgs(args)
			newSess, err := b.spawnSession(agent.ID, dir, fp, args, nil)
			if err != nil {
				if b.sessions[agent.ID] == sess {
					delete(b.sessions, agent.ID)
				}
				b.sessMu.Unlock()
				return nil, err
			}
			b.sessions[agent.ID] = newSess
			b.sessMu.Unlock()
			sess = newSess
		}
	}

	// The backend is the authority on whether this turn actually resumed.
	// A live reused process carries context even when its JSONL has not been
	// flushed yet; only a newly spawned --session-id process is fresh.
	fresh := spawned && inv.bootstrapRecentContext
	userMessage = injectSessionContexts(userMessage, opts, !fresh)
	if fresh && opts.FreshSessionContext == "" && opts.RecentMessagesContext != "" {
		userMessage = injectRecentMessagesContext(userMessage, opts.RecentMessagesContext)
	}

	// A question can be surfaced whenever the caller wired an answer channel.
	// Automated turns surface it too (held with a timeout by handleControlRequest)
	// instead of auto-denying; only turns with no answer channel deny inline.
	canAnswer := opts.OnQuestionReady != nil
	ch, err := sess.startTurn(ctx, agent, userMessage, canAnswer, opts.AutomatedTrigger)
	if err == nil {
		if opts.OnSteerReady != nil {
			opts.OnSteerReady(sess.turnSteerFunc())
		}
		// qstate is shared across every turn on this persistent process, so
		// re-wire its resolved-callback each turn to whatever the current
		// Chat() call passed (they all close over the same stable agentID,
		// but keeping this fresh avoids relying on that coincidence).
		sess.qstate.setOnResolved(opts.OnQuestionResolved)
		if canAnswer {
			opts.OnQuestionReady(sess.qstate.answer)
		}
		return ch, nil
	}
	// ErrAgentBusy means the session is legitimately mid-turn (e.g. a
	// background notification turn) — surface it without killing the process.
	if errors.Is(err, ErrAgentBusy) {
		return nil, err
	}
	// A dead session or write failure: drop it and let the next turn respawn.
	b.sessMu.Lock()
	if b.sessions[agent.ID] == sess {
		sess.close()
		delete(b.sessions, agent.ID)
	}
	b.sessMu.Unlock()
	return nil, err
}

// sessionDiedInUse reports whether the just-spawned process exited within the
// window with a "session id already in use" error. Returns false as soon as
// the window elapses with the process still alive (the healthy case), so it
// only adds latency to a genuinely-colliding cold spawn.
func (b *ClaudeBackend) sessionDiedInUse(s *claudeSession, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		dead := s.state == sessDead
		s.mu.Unlock()
		if dead {
			stderr := ""
			if s.stderr != nil {
				stderr = strings.ToLower(s.stderr.String())
			}
			return strings.Contains(stderr, "already in use")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// spawnSession starts a new persistent CLI process and its readLoop. Caller
// holds sessMu. keyed is nil for the agent's main chat; for a keyed lingering
// session it carries the conversation key and the turn env options.
func (b *ClaudeBackend) spawnSession(agentID, dir, fp string, args []string, keyed *keyedSpawn) (*claudeSession, error) {
	claudePath, err := exec.LookPath("claude")
	if err != nil {
		return nil, err
	}
	execArgs, cleanupSystemPrompt, err := materializeClaudeSystemPrompt(args)
	if err != nil {
		return nil, err
	}
	procCtx, procCancel := context.WithCancel(context.Background())
	fail := func(err error) (*claudeSession, error) {
		procCancel()
		cleanupSystemPrompt()
		return nil, err
	}
	cmd := exec.CommandContext(procCtx, claudePath, execArgs...)
	removeEnv := []string{"CLAUDE_CODE", "CLAUDECODE", "AGENT_BROWSER_SESSION", "AGENT_BROWSER_COOKIE_DIR"}
	if b.proxyURL != "" {
		removeEnv = append(removeEnv, customProxyRemoveEnvPrefixes()...)
	}
	cmd.Env = filterEnv(removeEnv, agentID, dir)
	if keyed != nil {
		// Same per-turn env as the one-shot path (KOJO_SESSION_KEY): the key
		// is stable for the conversation, so fixing it at spawn is exact.
		cmd.Env = appendKojoTurnEnv(cmd.Env, keyed.opts)
	}
	cmd.Env = append(cmd.Env, claudeProcessEnv...)
	if b.proxyURL != "" {
		cmd.Env = appendCustomProxyEnv(cmd.Env, b.proxyURL)
		cmd.Env = append(cmd.Env, "NO_PROXY=127.0.0.1,localhost")
	}
	cmd.Dir = dir
	// Run the CLI in its own process group so background-subagent children
	// (Task/Bash run_in_background) can be signalled as a group. A parent-only
	// kill leaves those children orphaned, and an orphaned child keeps the
	// deterministic session id open — the next spawn then fails with
	// "Session ID already in use".
	setProcGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			// Negative pid → signal the whole process group (parent + children).
			_ = termProcGroup(cmd.Process.Pid)
			return cmd.Process.Signal(syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = 10 * time.Second

	var stderrBuf bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderrBuf, limit: 4096}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fail(err)
	}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}

	s := &claudeSession{
		cleanupSystemPrompt: cleanupSystemPrompt,
		b:                   b,
		agentID:             agentID,
		dir:                 dir,
		logger:              b.logger,
		fingerprint:         fp,
		procCtx:             procCtx,
		procCancel:          procCancel,
		cmd:                 cmd,
		stdinW:              &claudeStdinWriter{w: stdinPipe},
		stderr:              &stderrBuf,
		state:               sessIdle,
		lastActivity:        time.Now(),
		poolKey:             agentID,
	}
	if keyed != nil {
		s.keyed = true
		s.sessionKey = keyed.sessionKey
		s.poolKey = keyedPoolKey(agentID, keyed.sessionKey)
		s.keyedConfigFP = fingerprintKeyedArgs(args)
	}
	s.qstate = newClaudeQuestionState(s.stdinW)
	s.qstate.onWriteFailure = func() { _ = cmd.Process.Kill() }
	// Background-subagent tailer: surfaces Task(run_in_background) output that
	// outlives the spawning turn. Tied to procCtx so the poll loop dies with
	// the process. Only started when a handler is registered.
	// Keyed sessions never start it: the tailer attaches output to the MAIN
	// transcript, which a Slack-thread session must not touch.
	if b.onSubagentActivity != nil && keyed == nil {
		s.tailer = newSubagentTailer(agentID, dir, b.logger, s.currentSessionID, b.onSubagentActivity)
		go s.tailer.run(procCtx)
	}
	go s.readLoop(stdout)
	b.logger.Info("claude persistent session spawned", "agent", agentID, "keyed", keyed != nil)
	return s, nil
}

// currentSessionID returns the authoritative session id (from a result event)
// when known, else the deterministic id for this agent's main chat — the only
// chat kind that uses a persistent session, so sessionKey is always empty here.
func (s *claudeSession) currentSessionID() string {
	s.mu.Lock()
	sid := s.sessionID
	s.mu.Unlock()
	if sid != "" {
		return sid
	}
	if s.keyed {
		return expectedClaudeSessionID(s.agentID, s.sessionKey, false)
	}
	return agentIDToUUID(s.agentID)
}

// awaitDead polls (bounded by timeout) until the session process has fully
// terminated (state sessDead, set by onEOF after cmd.Wait). Used before
// respawning with the same deterministic session id — the CLI rejects a
// second process on a session that is still open ("Session ID already in
// use").
func (s *claudeSession) awaitDead(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		dead := s.state == sessDead
		s.mu.Unlock()
		if dead {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.logger.Warn("claude session did not exit within grace; spawning anyway", "agent", s.agentID)
}

// stateSnapshot returns the current session state under the lock. Used by
// callers (e.g. the respawn debug log) that must read state without holding mu.
func (s *claudeSession) stateSnapshot() sessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// isDead reports whether onEOF has finished tearing the session down.
func (s *claudeSession) isDead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == sessDead
}

// healthy reports whether the session can serve a turn with the given spawn
// fingerprint (same model/effort/system prompt/MCP config and not dead).
func (s *claudeSession) healthy(fp string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state != sessDead && s.fingerprint == fp
}

// startTurn registers a solicited turn, writes the user message onto the live
// stdin, and returns the turn's event channel. The returned channel receives
// streaming events and a terminal done/error, then closes.
func (s *claudeSession) startTurn(ctx context.Context, agent *Agent, userMessage string, canAnswer, automated bool) (<-chan ChatEvent, error) {
	s.mu.Lock()
	if s.state == sessDead || s.closing {
		s.mu.Unlock()
		return nil, ErrAgentNotBusy
	}
	if s.state == sessInTurn {
		s.mu.Unlock()
		return nil, ErrAgentBusy
	}
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	s.stopGraceLocked()
	sink := make(chan ChatEvent, 64)
	done := make(chan struct{})
	s.state = sessInTurn
	s.unsolicited = false
	s.turnCanAnswer = canAnswer
	s.turnAutomated = automated
	s.turnAborted = false
	s.turnSink = sink
	s.turnCtx = ctx
	s.turnDone = done
	s.turnSteer = &claudeTurnSteer{stdinW: s.stdinW}
	steerGate := s.turnSteer
	// A fresh solicited turn disarms the queued-steer reaper: whatever was
	// queued has either been consumed already or will be answered within
	// this turn the user just started — killing it would eat their turn.
	s.killQueuedSteerTurns = 0
	s.notificationNext = false
	s.lastActivity = time.Now()
	s.acc = newTurnAccumulator(s.logger, func(e ChatEvent) bool {
		return sessionSend(ctx, sink, e)
	})
	s.mu.Unlock()

	if err := s.stdinW.writeUserLine(userMessage); err != nil {
		// Single-writer rule: only readLoop/onEOF may close turnSink. Closing
		// it here would race a concurrent readLoop send → panic. Instead force
		// process teardown; onEOF drives the registered turn to a terminal
		// error event and closes the sink.
		s.close()
		return nil, err
	}

	// Watch the turn context: on abort, interrupt the running turn (the
	// process stays alive). The turn ends normally via the ensuing
	// result/error_during_execution event.
	escalation := claudeInterruptEscalation // read once, before the watcher outlives the call
	go func() {
		select {
		case <-ctx.Done():
			// The caller cancels ctx via defer AFTER a normal completion
			// too, so both select arms can be ready at once and this arm
			// can win. Re-check under the session lock that THIS turn is
			// still the running one (turnDone identity) before firing any
			// abort work — otherwise a deny/interrupt could land on an
			// idle session or, worse, on the NEXT turn.
			isStale := func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.turnDone != done || s.state != sessInTurn
			}
			if isStale() {
				return
			}
			// Keyed (Slack/WebUI thread) turns share the main chat's stop
			// semantics: the interrupt ends only the running turn (and its
			// foreground tool); run_in_background tasks keep running on the
			// live process (verified against claude 2.1.280), so the session
			// lingers for them exactly like a turn that ended normally.
			// Explicit task stops go through the background-session API.
			// Start the escalation timer BEFORE the control writes and fire them
			// in their own goroutine: a wedged stdin pipe must not delay
			// escalation. Without this the session could sit in sessInTurn
			// forever and the Manager's busy/drain paths would never clear.
			// Deny any question the model is blocked on FIRST (so the CLI can
			// act on the interrupt rather than idling on an unanswered
			// control_response), then interrupt. close() EOFs stdin then cancels
			// the process group; the readLoop's onEOF fails the turn and marks
			// the session dead, so the next turn respawns via --resume.
			go func() {
				// Re-check inside the goroutine too: it may be scheduled
				// arbitrarily late, after this turn completed or the next
				// one started, and both the deny and the interrupt write
				// are process-global — neither may hit a successor turn.
				if isStale() {
					return
				}
				s.qstate.denyAllPending("turn aborted")
				s.interruptIfCurrent(done)
			}()
			select {
			case <-done:
				// The turn ended after our interrupt — but interrupt does
				// not discard steer lines still queued on stdin, and the
				// CLI will auto-start a fresh turn per queued line. Arm
				// the reaper so openUnsolicitedLocked interrupts those
				// auto-turns instead of letting the "stopped" turn
				// visibly resume. Deadline bounds the blast radius: a
				// genuine background notification arriving later must not
				// be killed by a stale abort.
				if n := int(steerGate.writes.Load()); n > 0 {
					s.mu.Lock()
					// Re-check turn identity before arming: this goroutine
					// can be scheduled late, after a successor solicited
					// turn already started (and deliberately disarmed the
					// reaper in startTurn). The turn teardown nils
					// s.turnDone at the result boundary and every
					// startTurn/openUnsolicitedLocked replaces it, so
					// nil (idle, no successor yet) or OUR done (teardown
					// not reached yet) proves no successor turn exists;
					// anything else means a successor already started and
					// arming now would override its deliberate disarm.
					if s.turnDone == nil || s.turnDone == done {
						s.killQueuedSteerTurns = n
						// Deadline is deliberately tight: the CLI starts the
						// queued-steer auto-turn ~1s after the aborted
						// turn's result (measured), and a stale armed
						// counter would kill a genuine background
						// notification arriving in the window.
						s.killQueuedSteerUntil = time.Now().Add(5 * time.Second)
					}
					s.mu.Unlock()
				}
			case <-time.After(escalation):
				if s.keyed {
					// The kill takes the background tasks with it; unlike an
					// answered interrupt this is not what the stop asked for,
					// so report them as abandoned (onEOF) with the reason.
					s.mu.Lock()
					if s.turnDone != done || s.state != sessInTurn {
						s.mu.Unlock()
						return
					}
					s.procAborted = true
					if s.closeReason == "" {
						s.closeReason = keyedInterruptKillReason
					}
					s.setClosingLocked()
					s.mu.Unlock()
				}
				s.logger.Warn("claude interrupt unanswered; killing session process", "agent", s.agentID)
				// Kill the process group directly — close() funnels through
				// the stdin mutex, which a wedged interrupt write may hold.
				s.forceKill()
			}
		case <-done:
		}
	}()

	return sink, nil
}

// turnSteerFunc returns the SteerFunc for the turn just started by startTurn.
// It closes over the per-turn steer gate (turnSteer) rather than the raw
// stdin writer so a steer racing the turn's result is refused instead of
// silently writing to a pipe the CLI stopped reading for that turn.
func (s *claudeSession) turnSteerFunc() SteerFunc {
	s.mu.Lock()
	ts := s.turnSteer
	s.mu.Unlock()
	if ts == nil {
		return s.stdinW.writeUserLine
	}
	return ts.writeUserLine
}

// markTurnSteerOver closes the current turn's steer window. Called at the
// earliest point the turn is known over (the result boundary and process
// exit) so a late fire-and-forget steer maps to ErrAgentNotBusy.
func (s *claudeSession) markTurnSteerOver() {
	s.mu.Lock()
	ts := s.turnSteer
	s.mu.Unlock()
	ts.markOver()
}

// interrupt sends the CLI interrupt control request to abort the running turn
// without killing the process.
// interruptIfCurrent writes the interrupt only while the turn identified by
// done is still the running one. The identity check and the write both happen
// under the stdin mutex, which a successor turn's first user line also takes,
// so a late abort either lands on stdin ahead of that line (the CLI applies it
// to the finished turn — a no-op once its result is out) or is skipped; it can
// never interrupt the successor. Lock order: stdinW.mu → s.mu (no path takes
// the stdin mutex while holding s.mu).
func (s *claudeSession) interruptIfCurrent(done chan struct{}) {
	line, _ := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": "kojo-interrupt-" + generateMessageID(),
		"request":    map[string]any{"subtype": "interrupt"},
	})
	s.stdinW.mu.Lock()
	defer s.stdinW.mu.Unlock()
	s.mu.Lock()
	current := s.turnDone == done && s.state == sessInTurn
	s.mu.Unlock()
	if current && !s.stdinW.closed {
		_, _ = s.stdinW.w.Write(append(line, '\n'))
	}
}

func (s *claudeSession) interrupt() {
	line, _ := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": "kojo-interrupt-" + generateMessageID(),
		"request":    map[string]any{"subtype": "interrupt"},
	})
	s.stdinW.mu.Lock()
	if !s.stdinW.closed {
		_, _ = s.stdinW.w.Write(append(line, '\n'))
	}
	s.stdinW.mu.Unlock()
}

// handleControlRequest resolves a can_use_tool control_request against the
// active turn. Questions on an automated/unsolicited turn (or with no active
// solicited turn) are auto-denied; questions on a watched user turn are
// registered and surfaced via the turn sink; non-question tools auto-allow.
func (s *claudeSession) handleControlRequest(cr *controlRequestMsg) {
	s.mu.Lock()
	acc := s.acc
	// A question can only be surfaced/answered on a live turn that wired an
	// answer channel. Otherwise force the immediate-deny path (qstate nil).
	noChannel := !s.turnCanAnswer || s.state != sessInTurn || acc == nil
	// Unsolicited (background notification) and system-triggered turns are
	// automated: hold the question with a timeout rather than until turn end.
	automated := s.turnAutomated || s.unsolicited
	s.mu.Unlock()
	send := func(ChatEvent) bool { return true }
	if acc != nil {
		send = acc.send
	}
	qstate := s.qstate
	if noChannel {
		qstate = nil
	}
	var questionTimeout time.Duration
	if automated {
		questionTimeout = automatedQuestionTimeout
	}
	handleControlRequest(cr, s.stdinW, qstate, questionTimeout, s.logger, send)
}

// readLoop parses the process stdout for its whole lifetime, demuxing turns.
func (s *claudeSession) readLoop(stdout interface{ Read([]byte) (int, error) }) {
	// Skip-mode scanner: a single oversized stream-json line (e.g. a
	// tool_result carrying a base64 image Read) must drop only that event,
	// NOT kill the read loop. With the old fixed-cap bufio.Scanner the loop
	// died silently on ErrTooLong while the CLI process kept working: every
	// subsequent tool_use / tool_result vanished from the record and the
	// turn ended as a spurious "制限時間超過" timeout.
	scanner := newSkippingLineScanner(stdout)
	loggedSkips := 0
	for scanner.Scan() {
		if n := scanner.Skipped(); n > loggedSkips {
			s.logger.Warn("claude stream: dropped oversized JSONL line(s); event content lost, stream continues",
				"dropped", n-loggedSkips, "totalDropped", n)
			loggedSkips = n
		}
		line := scanner.Text()
		if line == "" {
			continue
		}
		if cr, ok := maybeControlRequest(line); ok {
			s.handleControlRequest(cr)
			continue
		}
		event, rawParent, ok := decodeClaudeStreamLine(line, s.logger)
		if !ok {
			continue
		}

		// A background-subagent notification result carries
		// origin.kind=="task-notification". Empirically (claude 2.1.201) the
		// CLI serializes turns: such a result is emitted only while the session
		// is idle, and mid-turn background completions instead surface as
		// `system` subtype=task_notification events folded into the active turn.
		// This flag drives the defensive demux for the rare interleave where a
		// notification result nonetheless arrives during a solicited turn.
		notifResult := event.Type == "result" && event.Origin != nil && event.Origin.Kind == "task-notification"

		if _, ok := backgroundTaskCount(event); ok {
			s.onBackgroundTasksChanged(event.Tasks)
		}
		s.onTaskLifecycleEvent(event)

		s.mu.Lock()
		if s.state == sessInTurn && !s.unsolicited && notifResult {
			// Route the racing notification to a SEPARATE unsolicited
			// accumulator: never feed it to the solicited turn's accumulator
			// (it would pollute the user turn's content) and never let it
			// complete the user turn.
			s.lastActivity = time.Now()
			s.mu.Unlock()
			s.absorbNotification(event, rawParent)
			continue
		}
		if s.state != sessInTurn {
			// Only a meaningful event (model output) starts an unsolicited
			// turn. Stray idle events — a trailing rate_limit_event, a lone
			// system/init the CLI emits when ready for the next turn, a
			// control_response — must NOT open a turn: nothing would ever
			// close it (no result follows) and the agent would wedge busy
			// forever.
			if !isTurnOpeningEvent(event) {
				s.lastActivity = time.Now()
				s.mu.Unlock()
				// A rate_limit_event arriving while idle (post-result usage
				// telemetry) opens no turn, but the snapshot must still be
				// recorded — the idle path has no turn sink to carry it to the
				// Manager tap, so route it directly.
				if event.Type == "rate_limit_event" && event.RateLimitInfo != nil && s.b.onRateLimit != nil {
					s.b.onRateLimit(s.agentID, *event.RateLimitInfo)
				}
				continue
			}
			s.openUnsolicitedLocked()
		}
		acc := s.acc
		if event.SessionID != "" {
			s.sessionID = event.SessionID
		}
		s.lastActivity = time.Now()
		s.mu.Unlock()

		if acc == nil { // background handler unavailable; drop
			continue
		}
		isResult := acc.feed(event, rawParent)
		if isResult {
			// Demux by origin: a solicited (user) turn must terminate only on
			// its OWN result (no origin). A "task-notification" result belongs
			// to a background subagent from an EARLIER turn that happened to
			// finish mid-turn — ignore it here so it doesn't truncate the
			// active user turn. An unsolicited turn terminates on any result.
			s.mu.Lock()
			unsolicited := s.unsolicited
			s.mu.Unlock()
			if unsolicited || acc.res.origin != "task-notification" {
				// Close the steer window at the earliest point the turn is
				// known over — BEFORE completeTurn's bookkeeping — so a steer
				// racing this result returns ErrAgentNotBusy instead of
				// injecting into a pipe the CLI stopped reading for this turn.
				s.markTurnSteerOver()
				s.completeTurn()
			}
		}
	}
	if n := scanner.Skipped(); n > loggedSkips {
		s.logger.Warn("claude stream: dropped oversized JSONL line(s) at stream end",
			"dropped", n-loggedSkips, "totalDropped", n)
	}
	if err := scanner.Err(); err != nil {
		s.logger.Error("claude stream: read loop terminated by error", "err", err)
	}
	s.onEOF()
}

// isTurnOpeningEvent reports whether an event arriving while the session is
// idle should begin an unsolicited (background notification) turn. Only events
// that carry actual model output qualify; bookkeeping events (system,
// rate_limit_event, control_response) are ignored so a stray trailing event
// never opens a turn that will never see a result.
func isTurnOpeningEvent(e claudeStreamEvent) bool {
	switch e.Type {
	case "assistant", "content_block_start", "content_block_delta", "content_block_stop", "user":
		return true
	case "result":
		// A lone result with content/origin (e.g. a notification turn whose
		// only body is the result text) still forms a real turn.
		return e.Result != "" || e.Origin != nil
	default:
		return false
	}
}

// openUnsolicitedLocked begins a background (notification) turn. Caller holds
// mu. If no background handler is registered, acc stays nil and the events are
// dropped.
func (s *claudeSession) openUnsolicitedLocked() {
	handler := s.backgroundHandler()
	if handler == nil {
		return
	}
	if s.keyed {
		// A notification turn is activity: the idle grace must not close
		// the process under it.
		s.stopGraceLocked()
	}
	sink := make(chan ChatEvent, 64)
	s.state = sessInTurn
	s.unsolicited = true
	// An unsolicited turn is automated, but a watching human can still answer an
	// AskUserQuestion it raises — the answer func is handed to the background
	// turn handler below, and turnCanAnswer lets handleControlRequest surface the
	// card (held with a timeout since unsolicited turns count as automated).
	// Keyed (Slack-thread) notification turns have no answer surface: deny
	// questions inline instead of holding them.
	s.turnCanAnswer = !s.keyed
	s.turnAborted = false
	s.turnSink = sink
	s.turnCtx = context.Background()
	s.turnDone = make(chan struct{})
	var bgSteer SteerFunc
	if s.keyed {
		// Keyed sessions accept a user message arriving mid-notification-turn
		// as a steer (see steerIntoUnsolicited); give the turn its own gate.
		s.turnSteer = &claudeTurnSteer{stdinW: s.stdinW}
		bgSteer = s.turnSteer.writeUserLine
	}
	s.acc = newTurnAccumulator(s.logger, func(e ChatEvent) bool {
		return sessionSend(context.Background(), sink, e)
	})
	// abort lets the Manager's Abort interrupt this turn on the CLI itself.
	// turnDone identity pins it to THIS turn: a late abort (user mashing stop
	// around the turn boundary) must never interrupt a successor turn.
	abortTurn := s.turnDone
	abortEscalation := claudeInterruptEscalation
	abortWorker := func() {
		// Fully async: callers include Manager.Abort (WS main loop) — a
		// deny/interrupt write to a wedged stdin, or the 10s escalation
		// wait, must never block them.
		go func() {
			s.mu.Lock()
			stale := s.turnDone != abortTurn || s.state != sessInTurn
			s.mu.Unlock()
			if stale {
				return
			}
			// Mirror the solicited abort watcher: deny any question the
			// model is blocked on first (so the CLI can act on the
			// interrupt instead of idling on an unanswered
			// control_response), then interrupt, then escalate to a
			// process-group kill if the turn's result never arrives —
			// without the escalation a wedged CLI would leave the busy
			// slot stuck until a kojo restart.
			s.qstate.denyAllPending("turn aborted")
			// Identity-checked under the stdin mutex: a late worker must
			// not interrupt a successor turn.
			s.interruptIfCurrent(abortTurn)
			select {
			case <-abortTurn:
			case <-time.After(abortEscalation):
				// Re-check identity before the kill: when the timer and
				// the turn's completion race, select picks arbitrarily —
				// a process-group kill must never land after the turn
				// already ended (it would take out a successor turn).
				s.mu.Lock()
				stale := s.turnDone != abortTurn || s.state != sessInTurn
				if !stale && s.keyed {
					// Closing in the same critical section: no successor
					// turn can start on the process about to be killed,
					// and its pending tasks are reported with the reason.
					if s.closeReason == "" {
						s.closeReason = keyedInterruptKillReason
					}
					s.setClosingLocked()
				}
				s.mu.Unlock()
				if stale {
					return
				}
				s.logger.Warn("claude interrupt unanswered on unsolicited turn; killing session process", "agent", s.agentID)
				s.forceKill()
			}
		}()
	}
	abort := func() {
		// Record intent synchronously. The result/EOF can already be buffered,
		// so deferring this bit to the worker would let completion win the race
		// and surface an intentional interrupt as a real error.
		s.mu.Lock()
		stale := s.turnDone != abortTurn || s.state != sessInTurn
		if !stale {
			s.turnAborted = true
		}
		s.mu.Unlock()
		if !stale {
			abortWorker()
		}
	}
	go handler(sink, s.qstate.answer, abort, bgSteer)
	// Queued-steer reaper: this unsolicited turn is (within the deadline)
	// the CLI auto-consuming a steer line queued behind an aborted turn.
	// Interrupt it immediately — the operator already said stop. The
	// interrupt is sent from a goroutine so the shared readLoop (our
	// caller) never blocks behind the stdin mutex.
	notification := s.notificationNext
	s.notificationNext = false
	if s.killQueuedSteerTurns > 0 {
		if notification && time.Now().Before(s.killQueuedSteerUntil) {
			// A background task finished right after the stop: this is the
			// CLI's notification turn, not a queued steer line. A turn stop
			// must not cost the task's result, so spare it; the counter stays
			// armed for a queued-steer turn that may still follow.
			s.logger.Info("sparing background notification turn from the queued-steer reaper", "agent", s.agentID)
		} else if time.Now().Before(s.killQueuedSteerUntil) {
			s.killQueuedSteerTurns--
			s.turnAborted = true // caller holds s.mu
			s.logger.Info("interrupting queued-steer auto-turn after abort", "agent", s.agentID, "remaining", s.killQueuedSteerTurns)
			// abortWorker is identity-pinned to THIS turn and runs async
			// itself, so it can neither block the readLoop (our caller)
			// nor interrupt a successor turn.
			abortWorker()
		} else {
			s.killQueuedSteerTurns = 0
		}
	}
}

// absorbNotification handles a task-notification result that raced into an
// active solicited turn: it builds a throwaway unsolicited accumulator +
// background turn from just that result, fully isolated from the solicited
// turn's accumulator and completion. If no background handler is registered the
// notification is dropped.
func (s *claudeSession) absorbNotification(event claudeStreamEvent, rawParent string) {
	handler := s.backgroundHandler()
	if handler == nil {
		return
	}
	sink := make(chan ChatEvent, 32)
	acc := newTurnAccumulator(s.logger, func(e ChatEvent) bool {
		return sessionSend(context.Background(), sink, e)
	})
	// nil abort: the absorbed notification is already complete — there is
	// nothing running on the CLI to interrupt.
	go handler(sink, s.qstate.answer, nil, nil)
	acc.feed(event, rawParent)
	res := acc.finalize()
	turnUsage := s.turnUsageDelta(res)
	finalText := finalStreamText(res, res.resultError != "")
	if finalText == "" {
		if res.resultError != "" {
			sessionSend(context.Background(), sink, ChatEvent{Type: "error", ErrorMessage: res.resultError, BackendDiagnostic: res.backendDiagnostic})
		}
		close(sink)
		return
	}
	if res.fullText == "" {
		sessionSend(context.Background(), sink, ChatEvent{Type: "text", Delta: finalText})
	}
	msg := assembleAssistantMessage(finalText, res.thinking, res.toolUses, turnUsage)
	sessionSend(context.Background(), sink, ChatEvent{Type: "done", Message: msg, Usage: turnUsage, ErrorMessage: res.resultError, BackendDiagnostic: res.backendDiagnostic})
	close(sink)
}

// completeTurn finalizes the active turn at its result boundary: assembles and
// emits the terminal done event, closes the turn sink, and returns to idle.
func (s *claudeSession) completeTurn() {
	s.mu.Lock()
	acc := s.acc
	sink := s.turnSink
	unsolicited := s.unsolicited
	done := s.turnDone
	turnCtx := s.turnCtx
	turnAborted := s.turnAborted
	s.acc = nil
	s.turnSink = nil
	s.turnCtx = nil
	s.state = sessIdle
	s.unsolicited = false
	s.turnAborted = false
	s.turnDone = nil
	s.armReapLocked()
	// Keyed sessions decide here whether to linger (tasks pending) or close.
	lingerPending := 0
	closeKeyed := false
	if s.keyed {
		lingerPending, closeKeyed = s.afterKeyedTurnLocked(unsolicited)
	}
	s.mu.Unlock()
	if closeKeyed {
		defer s.closeKeyed("")
	}

	// Backfill (Option C): a turn just ended, so any background subagent it
	// spawned may have flushed transcript lines the poll loop hasn't picked up
	// yet. Kick an immediate scan off the readLoop goroutine to cut latency.
	if s.tailer != nil {
		go s.tailer.scanOnce()
	}

	// Release any question left unanswered at the turn boundary (abort path).
	s.qstate.denyAllPending("turn ended before the question was answered")

	if acc == nil || sink == nil {
		return
	}
	res := acc.finalize()

	// result.modelUsage is cumulative per CLI process; convert to this turn's
	// delta so the persisted per-turn usage isn't inflated by prior turns.
	// Done BEFORE the empty-turn drop below so a dropped (content-less)
	// unsolicited turn still advances prevUsage — otherwise its cumulative
	// tokens would be re-charged to the next visible turn's delta.
	turnUsage := s.turnUsageDelta(res)

	// Unsolicited turns with no content (stray rate-limit events etc.) must
	// not persist an empty message: close the sink without a done event so
	// the background handler drops it.
	if unsolicited && res.fullText == "" && res.lastAssistantText == "" && len(res.toolUses) == 0 {
		if res.resultError != "" && !turnAborted {
			sessionSend(turnCtx, sink, ChatEvent{Type: "error", ErrorMessage: res.resultError, BackendDiagnostic: res.backendDiagnostic})
		}
		close(sink)
		if done != nil {
			close(done)
		}
		return
	}

	turnError := ""
	if !turnAborted && (turnCtx == nil || turnCtx.Err() == nil) {
		turnError = res.resultError
	}
	// A stopped keyed turn ends here (the interrupt's result) with its
	// partial content and the cancel/timeout marker, like the per-turn
	// path's emitCancelDone. Its terminal event must survive the cancelled
	// turn ctx (the consumer drains until the terminal), so it is sent on a
	// background ctx (still bounded by sessionSend's ceiling).
	keyedCancelled := s.keyed && !unsolicited && turnCtx != nil && turnCtx.Err() != nil
	sendCtx := turnCtx
	if keyedCancelled {
		turnError = cancelErrMessage(turnCtx)
		sendCtx = context.Background()
	}
	finalText := finalStreamText(res, turnError != "")
	if keyedCancelled {
		// Partial content as streamed (emitCancelDone parity).
		finalText = mergeStreamTexts(res)
	}
	// Session recovery re-reads the JSONL's last assistant text; for a
	// stopped turn that is the PREVIOUS turn's reply, never this one's.
	if finalText == "" && !keyedCancelled && res.backendDiagnostic == nil {
		recoverID := res.streamSessionID
		if recoverID == "" {
			recoverID = s.sessionID
		}
		if recoverID != "" {
			if t := recoverFromSession(s.agentID, recoverID, s.logger); t != "" {
				finalText = t
			}
		}
	}
	if finalText != "" && res.fullText == "" {
		sessionSend(sendCtx, sink, ChatEvent{Type: "text", Delta: finalText})
	}
	msg := assembleAssistantMessage(finalText, res.thinking, res.toolUses, turnUsage)
	sessionSend(sendCtx, sink, ChatEvent{Type: "done", Message: msg, Usage: turnUsage, ErrorMessage: turnError, BackendDiagnostic: res.backendDiagnostic, BackgroundTasksPending: lingerPending})
	close(sink)
	if done != nil {
		close(done)
	}
}

// turnUsageDelta converts a result's cumulative-per-process modelUsage into
// this turn's delta and advances prevUsage. Non-cumulative usage (stream
// accumulation when modelUsage is absent) is already per-turn and returned
// as-is. Always advances prevUsage for cumulative usage so no turn's tokens
// are double-counted, even if the turn itself is later dropped.
func (s *claudeSession) turnUsageDelta(res *streamParseResult) *Usage {
	if res.usage == nil || !res.usageCumulative {
		return res.usage
	}
	s.mu.Lock()
	prev := s.prevUsage
	s.prevUsage = *res.usage
	s.mu.Unlock()
	delta := &Usage{
		InputTokens:              res.usage.InputTokens - prev.InputTokens,
		OutputTokens:             res.usage.OutputTokens - prev.OutputTokens,
		CacheReadInputTokens:     res.usage.CacheReadInputTokens - prev.CacheReadInputTokens,
		CacheCreationInputTokens: res.usage.CacheCreationInputTokens - prev.CacheCreationInputTokens,
		CostUSD:                  res.usage.CostUSD - prev.CostUSD,
	}
	// Guard against negatives (counters reset mid-process): fall back to raw.
	if delta.InputTokens < 0 || delta.OutputTokens < 0 || delta.CacheReadInputTokens < 0 || delta.CacheCreationInputTokens < 0 {
		return res.usage
	}
	return delta
}

// onEOF handles process exit: any in-flight turn gets an error/done so its
// consumer unblocks, and the session is marked dead so the next turn respawns.
func (s *claudeSession) onEOF() {
	var waitErr error
	if s.cmd != nil {
		waitErr = s.cmd.Wait()
		// Reap any orphaned background-subagent children still in the process
		// group. If the parent was kill -9'd externally, its children survive
		// and keep the deterministic session id open — a group SIGKILL here
		// releases it before the next spawn so it won't hit "already in use".
		if s.cmd.Process != nil {
			_ = killProcGroup(s.cmd.Process.Pid)
		}
	}
	// Cancel procCtx so anything tied to it — notably the subagent tailer's
	// poll-loop ticker goroutine — stops. When the CLI exits on its own (EOF
	// on stdout) nothing else cancels it, so without this the ticker would
	// leak for the life of the daemon. Idempotent: a no-op when a close()/
	// reap/forceKill already cancelled it.
	if s.procCancel != nil {
		s.procCancel()
	}
	// The CLI is gone (Wait returned), so its system prompt file is no
	// longer needed.
	if s.cleanupSystemPrompt != nil {
		s.cleanupSystemPrompt()
	}
	stderr := ""
	if s.stderr != nil {
		stderr = strings.TrimSpace(s.stderr.String())
	}
	processError := stderr
	if processError == "" && waitErr != nil {
		processError = waitErr.Error()
	}
	if processError == "" {
		processError = "claude process exited"
	}
	s.logger.Info("claude persistent session exited",
		"agent", s.agentID,
		"stderr", headRunes(stderr, 300))

	if s.keyed {
		// Match the per-turn path: drop known-benign CLI stderr noise.
		processError = filterClaudeStderrNoise(stderr)
		if processError == "" && waitErr != nil {
			processError = waitErr.Error()
		}
		if processError == "" {
			processError = "claude process exited"
		}
	}

	s.mu.Lock()
	acc := s.acc
	sink := s.turnSink
	done := s.turnDone
	turnCtx := s.turnCtx
	turnAborted := s.turnAborted
	unsolicitedTurn := s.unsolicited
	s.acc = nil
	s.turnSink = nil
	s.turnCtx = nil
	s.turnDone = nil
	s.turnAborted = false
	s.state = sessDead
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	s.stopGraceLocked()
	abandoned := 0
	closeReason := s.closeReason
	procAborted := s.procAborted
	if s.keyed {
		s.stopLingerTimersLocked()
		s.releaseLingerSlotLocked()
		// Counted under the same lock that publishes sessDead, so a sync
		// close that observed the exit also observes the pending notice.
		s.b.beginKeyedExitNotice(s.agentID)
		// Every exit with tasks still pending is reported — including an
		// unanswered-interrupt kill (procAborted): a turn stop is meant to
		// leave the background tasks running, so losing them is news.
		abandoned = s.unrequestedTasksLocked()
		if s.pendingAtClose > abandoned {
			abandoned = s.pendingAtClose
		}
	}
	s.mu.Unlock()

	// A cancelled keyed solicited turn mirrors the per-turn path's
	// emitCancelDone: deliver the partial content with the cancel/timeout
	// marker so the response surface finalizes instead of reporting a crash.
	if s.keyed && procAborted && !unsolicitedTurn && sink != nil && turnCtx != nil && turnCtx.Err() != nil {
		var content, thinking string
		var toolUses []ToolUse
		var usage *Usage
		if acc != nil {
			res := acc.finalize()
			content, thinking, toolUses, usage = mergeStreamTexts(res), res.thinking, res.toolUses, res.usage
		}
		msg := assembleAssistantMessage(content, thinking, toolUses, usage)
		event := ChatEvent{Type: "done", Message: msg, Usage: usage, ErrorMessage: cancelErrMessage(turnCtx)}
		if acc != nil {
			event.BackendDiagnostic = acc.res.backendDiagnostic
		}
		sessionSend(context.Background(), sink, event)
		close(sink)
		sink = nil
	}

	// The process is gone: refuse any steer still racing this turn's end.
	s.markTurnSteerOver()

	// Process is gone; clear any pending question (writes fail harmlessly).
	s.qstate.denyAllPending("session process exited")

	if sink != nil {
		if acc != nil {
			res := acc.finalize()
			if res.backendDiagnostic != nil && !turnAborted {
				processError = res.resultError
			}
			finalText := finalStreamText(res, !turnAborted)
			if finalText != "" {
				errorMessage := processError
				if turnAborted {
					errorMessage = ""
				}
				sessionSend(turnCtx, sink, ChatEvent{Type: "done", Message: assembleAssistantMessage(finalText, res.thinking, res.toolUses, res.usage), Usage: res.usage, ErrorMessage: errorMessage, BackendDiagnostic: res.backendDiagnostic})
			} else if !turnAborted {
				sessionSend(turnCtx, sink, ChatEvent{Type: "error", ErrorMessage: processError, BackendDiagnostic: res.backendDiagnostic})
			}
		} else if !turnAborted {
			sessionSend(turnCtx, sink, ChatEvent{Type: "error", ErrorMessage: "claude process exited"})
		}
		close(sink)
	}
	if done != nil {
		close(done)
	}

	// Evict from the pool so a later turn spawns fresh.
	s.b.sessMu.Lock()
	if s.b.sessions[s.pk()] == s {
		delete(s.b.sessions, s.pk())
	}
	s.b.sessMu.Unlock()

	if abandoned > 0 {
		if closeReason == "" {
			closeReason = "process exited"
		}
		s.logger.Warn("keyed claude session exited with background tasks pending",
			"agent", s.agentID, "sessionKey", s.sessionKey, "pending", abandoned, "reason", closeReason)
	}
	// The bound surface is released only after the abandoned notice was handed
	// to it, so its credentials (e.g. the Hub relay ref) outlive the notice.
	if !s.keyed {
		return
	}
	surface := s.takeSurfaceAtExit()
	fn := s.b.onKeyedTasksAbandoned
	finish := func() {
		if surface != nil {
			surface.Release()
		}
		s.b.endKeyedExitNotice(s.agentID)
	}
	if abandoned > 0 && fn != nil {
		go func() {
			defer finish()
			fn(s.agentID, s.sessionKey, abandoned, closeReason, surface)
		}()
		return
	}
	finish()
}

// armReapLocked (re)starts the idle reap timer. Caller holds mu.
func (s *claudeSession) armReapLocked() {
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	if s.keyed {
		// Keyed sessions have their own linger/grace lifetime; the 30-min
		// main-chat idle reap does not apply.
		return
	}
	s.reapTimer = time.AfterFunc(sessionIdleTimeout, func() {
		// Mark dead UNDER the lock so a startTurn that races the timer either
		// wins (state becomes inTurn first → we observe not-idle and skip) or
		// loses (we set dead first → startTurn sees dead and respawns). This
		// closes the TOCTOU where reap could kill a just-started turn.
		s.mu.Lock()
		if s.state != sessIdle {
			s.mu.Unlock()
			return
		}
		s.state = sessDead
		s.reapTimer = nil
		s.mu.Unlock()

		s.logger.Info("claude persistent session idle-reaped", "agent", s.agentID)
		s.stdinW.close()
		if s.procCancel != nil {
			s.procCancel()
		}
		s.b.sessMu.Lock()
		if s.b.sessions[s.pk()] == s {
			delete(s.b.sessions, s.pk())
		}
		s.b.sessMu.Unlock()
	})
}

// close closes stdin and terminates the process. Safe to call multiple times.
func (s *claudeSession) close() {
	s.mu.Lock()
	if s.state == sessDead {
		s.mu.Unlock()
		return
	}
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	s.stopGraceLocked()
	grace := 2 * time.Second
	if s.keyed {
		s.setClosingLocked()
		s.stopLingerTimersLocked()
		// A keyed session with nothing pending exits on its own at stdin EOF
		// (exactly like today's per-turn close at result); give it time to
		// flush its session JSONL before force-cancelling.
		if s.pendingTasks == 0 && s.state == sessIdle {
			grace = keyedCloseGrace
		}
	}
	s.mu.Unlock()
	s.stdinW.close()
	// Give the process a brief chance to exit on its own after stdin EOF,
	// then force-cancel. The readLoop's onEOF marks the session dead.
	if s.procCancel != nil {
		go func() {
			select {
			case <-time.After(grace):
			case <-s.procCtx.Done():
			}
			s.procCancel()
		}()
	}
}

// forceKill cancels the process group immediately, bypassing stdin entirely —
// the stdin mutex may be held by a wedged write, so close() (which EOFs stdin
// first) is not safe to call from escalation paths. onEOF still runs off the
// readLoop and owns all cleanup.
func (s *claudeSession) forceKill() {
	if s.procCancel != nil {
		s.procCancel()
	}
	// procCancel is SIGTERM-based and a no-op when already cancelled — a
	// process that ignored the earlier TERM would survive it. SIGKILL the
	// group directly; ESRCH after exit is fine.
	if s.cmd != nil && s.cmd.Process != nil {
		_ = killProcGroup(s.cmd.Process.Pid)
	}
}

// closeClaudeSession terminates any live persistent claude process for the
// agent. No-op for non-claude backends or when the pool is empty. Called from
// the restart drain (async close is fine — the process only needs to be gone
// eventually).
func (m *Manager) closeClaudeSession(agentID string) {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		cb.CloseSession(agentID)
	}
}

// closeClaudeSessionSync is the synchronous variant used by destructive
// lifecycle paths (reset, archive/delete, device-switch handoff) that
// delete/transfer the session JSONL immediately after and must not race the
// old process re-creating files during its close grace.
func (m *Manager) closeClaudeSessionSync(agentID string) {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		cb.CloseSessionSync(agentID)
	}
}

// closeClaudeMainSessionSync is closeClaudeSessionSync for the main-chat
// process only: keyed (thread / Slack) processes keep running. Used by a
// rewind, which trims only the main session JSONL.
func (m *Manager) closeClaudeMainSessionSync(agentID string) {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		cb.CloseMainSessionSync(agentID)
	}
}

// claudeSessionInTurn reports whether the agent's persistent claude process is
// mid-turn. An idle live session is not busy.
func (m *Manager) claudeSessionInTurn(agentID string) bool {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		return cb.SessionInTurn(agentID)
	}
	return false
}

// CloseSession terminates any persistent process for the agent. Used by the
// Manager on reset, restart drain, device-switch quiesce, and archive/delete.
// Keyed (per-conversation) lingering sessions of the agent are closed too.
func (b *ClaudeBackend) CloseSession(agentID string) {
	for _, sess := range b.takeAgentSessions(agentID) {
		sess.markCloseReason("session closed")
		sess.close()
	}
}

// takeAgentSessions removes and returns every pooled session (main + keyed)
// owned by agentID.
func (b *ClaudeBackend) takeAgentSessions(agentID string) []*claudeSession {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	var out []*claudeSession
	for k, s := range b.sessions {
		if s.agentID == agentID {
			out = append(out, s)
			delete(b.sessions, k)
		}
	}
	return out
}

// closeSessionsSync closes the given sessions in parallel and waits (bounded)
// for each to exit, escalating to a group SIGKILL past the grace.
func closeSessionsSync(sessions []*claudeSession) {
	var wg sync.WaitGroup
	for _, sess := range sessions {
		wg.Add(1)
		go func(sess *claudeSession) {
			defer wg.Done()
			// close() funnels through the stdin mutex, which a wedged write can
			// hold indefinitely — run it async so the grace clock starts NOW and
			// the escalation below can never be postponed by a stuck pipe.
			go sess.close()
			sess.awaitDead(5 * time.Second)
			// The caller is about to delete/transfer session files — a process
			// that outlived the grace would race those destructive writes.
			// Escalate to an immediate group SIGKILL and wait once more (bounded).
			if !sess.isDead() {
				sess.logger.Warn("claude session survived sync close grace; force-killing", "agent", sess.agentID)
				sess.forceKill()
				sess.awaitDead(3 * time.Second)
			}
		}(sess)
	}
	wg.Wait()
}

// CloseSessionSync terminates the agent's persistent process AND waits
// (bounded) for it to fully exit before returning. Destructive lifecycle paths
// (context-threshold reset, archive/delete, device-switch handoff) delete or
// transfer the session JSONL immediately afterward and must not race the old
// process re-creating files during its async close grace. The restart drain,
// which only needs the process gone eventually, keeps the async CloseSession.
//
// Every session of the agent is closed — the main chat AND all keyed
// (Slack-thread) lingering sessions — because the destructive callers
// (reset, delete/archive, truncate_memory, device switch) invalidate them all.
func (b *ClaudeBackend) CloseSessionSync(agentID string) {
	sessions := b.takeAgentSessions(agentID)
	for _, s := range sessions {
		s.markCloseReason("agent session reset")
	}
	closeSessionsSync(sessions)
}

// CloseMainSessionSync is CloseSessionSync for the main-chat session only.
func (b *ClaudeBackend) CloseMainSessionSync(agentID string) {
	b.sessMu.Lock()
	var sessions []*claudeSession
	if s := b.sessions[agentID]; s != nil && s.agentID == agentID {
		sessions = append(sessions, s)
		delete(b.sessions, agentID)
	}
	b.sessMu.Unlock()
	for _, s := range sessions {
		s.markCloseReason("agent session reset")
	}
	closeSessionsSync(sessions)
}

// CloseSessionSyncExceptKeyed is CloseSessionSync minus the keyed session for
// preserveKey. A self-initiated device switch runs inside that keyed turn: the
// turn's tool call is the HTTP request driving the switch, so closing its
// process would kill the requester mid-response (exit 143) and drop the
// origin-conversation arrival capability with it. The preserved session is
// closed by the switch handler once the caller turn has finished.
func (b *ClaudeBackend) CloseSessionSyncExceptKeyed(agentID, preserveKey string) {
	if preserveKey == "" {
		b.CloseSessionSync(agentID)
		return
	}
	keep := keyedPoolKey(agentID, preserveKey)
	b.sessMu.Lock()
	var sessions []*claudeSession
	for k, s := range b.sessions {
		if s.agentID == agentID && k != keep {
			sessions = append(sessions, s)
			delete(b.sessions, k)
		}
	}
	b.sessMu.Unlock()
	for _, s := range sessions {
		s.markCloseReason("agent session reset")
	}
	closeSessionsSync(sessions)
}

// CloseAllSessions terminates every live persistent process. Used by the
// restart drain so a device switch / restart doesn't strand a process.
func (b *ClaudeBackend) CloseAllSessions() {
	for _, s := range b.takeAllSessions() {
		s.close()
	}
}

// CloseAllSessionsSync is CloseAllSessions that also waits (bounded,
// escalating to SIGKILL) for every process to exit.
func (b *ClaudeBackend) CloseAllSessionsSync() {
	closeSessionsSync(b.takeAllSessions())
}

// takeAllSessions empties the pool and returns its sessions, already
// marked with the shutdown close reason.
func (b *ClaudeBackend) takeAllSessions() []*claudeSession {
	b.sessMu.Lock()
	sessions := make([]*claudeSession, 0, len(b.sessions))
	for id, s := range b.sessions {
		sessions = append(sessions, s)
		delete(b.sessions, id)
	}
	b.sessMu.Unlock()
	for _, s := range sessions {
		s.markCloseReason("kojo shutting down")
	}
	return sessions
}

// CloseClaudeSession terminates the agent's persistent claude process, if any.
func (m *Manager) CloseClaudeSession(agentID string) { m.closeClaudeSession(agentID) }

// CloseClaudeSessionSync terminates the agent's persistent claude process and
// waits (bounded) for it to exit. Used by destructive paths that touch the
// session JSONL right after (e.g. the device-switch handoff).
func (m *Manager) CloseClaudeSessionSync(agentID string) { m.closeClaudeSessionSync(agentID) }

// CloseClaudeSessionSyncExceptKeyed closes every persistent claude process of
// the agent except the keyed session for preserveKey (empty = close all).
func (m *Manager) CloseClaudeSessionSyncExceptKeyed(agentID, preserveKey string) {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		cb.CloseSessionSyncExceptKeyed(agentID, preserveKey)
	}
}

// ClaudeKeyedSessionHandle returns an opaque identity of the keyed session
// currently pooled under sessionKey, or nil.
func (m *Manager) ClaudeKeyedSessionHandle(agentID, sessionKey string) any {
	cb, ok := m.backends["claude"].(*ClaudeBackend)
	if !ok || sessionKey == "" {
		return nil
	}
	cb.sessMu.Lock()
	defer cb.sessMu.Unlock()
	if sess := cb.sessions[keyedPoolKey(agentID, sessionKey)]; sess != nil {
		return sess
	}
	return nil
}

// CloseClaudeKeyedSessionIfSame closes the keyed session only while the pool
// still holds the session identified by handle.
func (m *Manager) CloseClaudeKeyedSessionIfSame(agentID, sessionKey string, handle any, reason string) bool {
	cb, ok := m.backends["claude"].(*ClaudeBackend)
	want, _ := handle.(*claudeSession)
	if !ok || want == nil || sessionKey == "" {
		return false
	}
	pk := keyedPoolKey(agentID, sessionKey)
	cb.sessMu.Lock()
	if cb.sessions[pk] != want {
		cb.sessMu.Unlock()
		return false
	}
	delete(cb.sessions, pk)
	cb.sessMu.Unlock()
	want.markCloseReason(reason)
	closeSessionsSync([]*claudeSession{want})
	return true
}

// CloseAllClaudeSessions terminates all persistent claude processes.
func (m *Manager) CloseAllClaudeSessions() {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		cb.CloseAllSessions()
	}
}

// CloseAllClaudeSessionsSync terminates all persistent claude processes
// and waits (bounded) for them to exit, so nothing the CLI does after
// its turn can race a caller that removes the data dir next.
func (m *Manager) CloseAllClaudeSessionsSync() {
	if cb, ok := m.backends["claude"].(*ClaudeBackend); ok {
		cb.CloseAllSessionsSync()
	}
}

// HasLiveSession reports whether a persistent process currently exists for the
// agent (used by lifecycle idle checks).
func (b *ClaudeBackend) HasLiveSession(agentID string) bool {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	for _, s := range b.sessions {
		if s.agentID == agentID {
			return true
		}
	}
	return false
}

// SessionInTurn reports whether the agent's persistent session is actively
// processing a turn (solicited or unsolicited). An idle live session is NOT
// busy for quiesce purposes.
func (b *ClaudeBackend) SessionInTurn(agentID string) bool {
	b.sessMu.Lock()
	sess := b.sessions[agentID]
	b.sessMu.Unlock()
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.state == sessInTurn
}

// headRunes returns the first n runes of s.
func headRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
