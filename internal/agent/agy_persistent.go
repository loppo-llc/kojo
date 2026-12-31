package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/loppo-llc/kojo/internal/proctree"
)

// agySessionIdleTimeout is how long an idle persistent agy process may sit
// with no turn activity before its stdin is closed and it exits. Matches
// claude's sessionIdleTimeout; var for tests.
var agySessionIdleTimeout = sessionIdleTimeout

// agyCloseGrace bounds how long a closing persistent agy process gets to exit
// cleanly after stdin EOF before we escalate to killing its descendant tree.
var agyCloseGrace = 5 * time.Second

// agyStdinWriter guards writes to a persistent agy process's stdin pipe.
type agyStdinWriter struct {
	mu     sync.Mutex
	w      io.WriteCloser
	closed bool
}

func (s *agyStdinWriter) writeLine(line []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrAgentNotBusy
	}
	n, err := s.w.Write(line)
	if err != nil {
		if errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) {
			return ErrAgentNotBusy
		}
		return err
	}
	if n != len(line) {
		return io.ErrShortWrite
	}
	return nil
}

func (s *agyStdinWriter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	_ = s.w.Close()
}

// agySessionFingerprint hashes the process-lifetime inputs for a persistent
// agy process. Changes to the shared rules (.agents/rules/kojo-system-*.md)
// are NOT included because agy re-reads always_on rules before every step.
func agySessionFingerprint(bin, model, effort, agentName, mcpConfig, conversationKey string) string {
	h := sha256.New()
	for _, s := range []string{bin, model, effort, agentName, mcpConfig, conversationKey} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// agyPersistentSession owns one live `agy` CLI process for an agent's main
// chat, kept alive across turns (--input-format stream-json).
type agyPersistentSession struct {
	b           *AgyBackend
	agentID     string
	poolKey     string
	sessionKey  string
	keyed       bool
	dir         string
	logger      *slog.Logger
	fingerprint string
	mcpConfig   string
	resumeID    string // conversation ID passed via --conversation at spawn

	procCtx    context.Context
	procCancel context.CancelFunc
	cmd        *exec.Cmd
	stdinW     *agyStdinWriter
	stderr     *bytes.Buffer
	release    func() // releases holdAgyWorkspace after the process exits

	identMu    sync.Mutex
	killOnce   sync.Once
	ident      proctree.Ident
	killed     chan struct{}
	identReady chan struct{}

	mu              sync.Mutex
	state           sessionState
	closing         bool
	closeAfterTurn  bool
	conversationID  string
	lastActivity    time.Time
	reapTimer       *time.Timer
	prevResultUsage Usage // cumulative result.usage for fallback delta when step usage is absent
	turnCount       int

	// current turn (guarded by mu)
	acc         *agyTurnAccumulator
	thoughts    *agyThoughtReader
	turnSink    chan ChatEvent
	turnCtx     context.Context
	turnExtra   string
	unsolicited bool
	turnAborted bool
	turnDone    chan struct{}
}

func (s *agyPersistentSession) awaitKill() {
	s.identMu.Lock()
	killed := s.killed
	s.identMu.Unlock()
	if killed != nil {
		<-killed
	}
}

func (s *agyPersistentSession) forceKill() {
	if s.procCancel != nil {
		s.procCancel()
	}
	if s.cmd == nil || s.cmd.Process == nil {
		return
	}
	if s.identReady != nil {
		<-s.identReady
	}
	s.killOnce.Do(func() {
		s.identMu.Lock()
		id := s.ident
		killed := make(chan struct{})
		s.killed = killed
		s.identMu.Unlock()
		proc := s.cmd.Process
		go func() {
			defer close(killed)
			if id == (proctree.Ident{}) {
				_ = proc.Kill()
				return
			}
			proctree.KillTreeIdent(proc.Pid, id, 5*time.Second)
		}()
	})
}

func (s *agyPersistentSession) currentConversationID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversationID
}

func (s *agyPersistentSession) healthy(fp string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state != sessDead && !s.closing && s.fingerprint == fp
}

func (s *agyPersistentSession) isDead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == sessDead
}

func (s *agyPersistentSession) awaitDead(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.isDead() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	s.logger.Warn("agy persistent session did not exit within grace", "agent", s.agentID)
}

func (s *agyPersistentSession) close() {
	s.mu.Lock()
	if s.state == sessDead {
		s.mu.Unlock()
		return
	}
	s.closing = true
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	s.mu.Unlock()

	s.stdinW.close()
	grace := agyCloseGrace
	go func() {
		select {
		case <-time.After(grace):
			if !s.isDead() {
				s.forceKill()
			}
		case <-s.procCtx.Done():
		}
	}()
}

func (s *agyPersistentSession) pk() string {
	if s.poolKey != "" {
		return s.poolKey
	}
	return s.agentID
}

func (s *agyPersistentSession) effectiveIdleTimeout() time.Duration {
	if s.keyed {
		if s.b != nil {
			return s.b.threadIdle.get(s.agentID)
		}
		return defaultThreadIdleTimeout
	}
	return agySessionIdleTimeout
}

func (s *agyPersistentSession) armReapLocked() bool {
	return s.armReapWithLocked(s.effectiveIdleTimeout())
}

func (s *agyPersistentSession) armReapWithLocked(timeout time.Duration) bool {
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	if timeout <= 0 {
		return false
	}
	s.reapTimer = time.AfterFunc(timeout, func() {
		s.mu.Lock()
		if s.state != sessIdle || s.closing {
			s.mu.Unlock()
			return
		}
		s.closing = true
		s.reapTimer = nil
		s.mu.Unlock()

		s.logger.Info("agy persistent session idle-reaped", "agent", s.agentID, "keyed", s.keyed)
		s.b.sessMu.Lock()
		if s.b.sessions[s.pk()] == s {
			delete(s.b.sessions, s.pk())
		}
		s.b.sessMu.Unlock()
		s.close()
	})
	return true
}

func (b *AgyBackend) backgroundHandler() BackgroundTurnFunc {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	return b.onBackgroundTurn
}

// evictConflictingSession releases any pooled session for agentID whose
// mcp_config.json differs from mcpConfig so a turn calling holdAgyWorkspace
// does not block until the idle reap timeout.
func (b *AgyBackend) evictConflictingSession(agentID, mcpConfig string) {
	b.sessMu.Lock()
	var idleClose []*agyPersistentSession
	var deadWait []*agyPersistentSession
	for pk, sess := range b.sessions {
		if sess == nil || sess.agentID != agentID || sess.mcpConfig == mcpConfig {
			continue
		}
		sess.mu.Lock()
		switch sess.state {
		case sessIdle:
			sess.closing = true
			sess.mu.Unlock()
			delete(b.sessions, pk)
			idleClose = append(idleClose, sess)
		case sessInTurn:
			sess.closeAfterTurn = true
			sess.mu.Unlock()
		default: // sessDead
			sess.mu.Unlock()
			delete(b.sessions, pk)
			deadWait = append(deadWait, sess)
		}
	}
	b.sessMu.Unlock()
	for _, sess := range idleClose {
		sess.close()
		sess.awaitDead(agyCloseGrace)
	}
	for _, sess := range deadWait {
		sess.awaitDead(agyCloseGrace)
	}
}

func (b *AgyBackend) chatViaSession(ctx context.Context, agent *Agent, userMessage string, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
	bin := agyPath()
	if bin == "" {
		return nil, fmt.Errorf("agy (Antigravity CLI) not found in PATH")
	}
	dir := agentDir(agent.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create agent dir: %w", err)
	}

	sessionKey := opts.SessionKey
	keyed := sessionKey != ""
	poolKey := agent.ID
	if keyed {
		poolKey = keyedPoolKey(agent.ID, sessionKey)
		b.threadIdle.record(agent, false)
	}

	sharedPrompt, extra := splitAgySystemPrompt(systemPrompt, opts.SystemPromptExtraApplied)
	mcpConfig, err := renderAgyMCPConfig(opts.MCPServers)
	if err != nil {
		return nil, fmt.Errorf("render agy MCP config: %w", err)
	}

	rulesFiles := map[string]string{}
	for name, body := range renderAgyRules(sharedPrompt) {
		rulesFiles[filepath.Join(agyRulesDir(dir), name)] = body
	}
	var agentName, defPath, defContent string
	if sharedPrompt != "" || extra != "" {
		body := agyAgentDefBody(extra)
		agentName = agyAgentName(body)
		defPath = agyAgentDefPath(dir, agentName)
		defContent = renderAgyAgentDef(agentName, body)
	}
	effectiveEffort := ""
	if agent.Effort != "" && ValidToolModelEffort(ToolGeminiAgy, agent.Model, agent.Effort) {
		effectiveEffort = agent.Effort
	}
	fp := agySessionFingerprint(bin, agent.Model, effectiveEffort, agentName, mcpConfig, opts.ConversationKey)

	storedID := readAgyConversationID(dir, sessionKey)
	staleStored := false
	if storedID != "" && !agyConversationExists(storedID) {
		b.logger.Info("agy: stored conversation is gone, starting fresh",
			"agent", agent.ID, "staleId", storedID)
		_ = os.Remove(agyConversationRefPath(dir, sessionKey))
		storedID = ""
		staleStored = true
	}
	needReset := storedID != "" && agyConversationResetDue(storedID, sessionKey, opts.AutomatedTrigger, agent.ID, agent.ResumeIdleDuration(), b.logger)

	for attempt := 0; attempt < 3; attempt++ {
		b.sessMu.Lock()
		sess := b.sessions[poolKey]
		var retire *agyPersistentSession
		if sess != nil {
			convID := sess.currentConversationID()
			convMismatch := staleStored ||
				(convID != "" && storedID != convID) ||
				(convID == "" && storedID != "" && sess.resumeID != storedID)
			if !sess.healthy(fp) || needReset || convMismatch {
				b.logger.Debug("agy persistent session respawn",
					"agent", agent.ID,
					"keyed", keyed,
					"healthy", sess.healthy(fp),
					"reset", needReset,
					"convMismatch", convMismatch)
				retire = sess
				delete(b.sessions, poolKey)
				sess = nil
			}
		}
		b.sessMu.Unlock()

		if retire != nil {
			retire.close()
			retire.awaitDead(agyCloseGrace)
		}

		if sess != nil {
			if err := syncAgyRules(dir, opts.PromptGeneration, rulesFiles); err != nil {
				return nil, fmt.Errorf("refresh agy rules: %w", err)
			}
			msg := injectSessionContexts(userMessage, opts, true)
			if convID := sess.currentConversationID(); convID != "" && agyResumeExtraChanged(readAgyConversationExtra(dir, convID), extra) {
				msg = agyResumeExtraNotice(extra) + msg
			}
			ch, err := sess.startTurn(ctx, msg, extra)
			if err == nil {
				return ch, nil
			}
			if errors.Is(err, ErrAgentBusy) {
				return nil, err
			}
			// Session died between healthy check and startTurn: drop it and respawn once.
			b.sessMu.Lock()
			if b.sessions[poolKey] == sess {
				delete(b.sessions, poolKey)
			}
			b.sessMu.Unlock()
			sess.close()
			sess.awaitDead(2 * time.Second)
			continue
		}

		// Spawn path: release any sibling session holding a different
		// mcp_config.json so holdAgyWorkspace never deadlocks.
		b.evictConflictingSession(agent.ID, mcpConfig)

		// Old session (if any) is already dead, so dropping the
		// conversation now cannot race a live agy process.
		resumeID := storedID
		if needReset && resumeID != "" {
			if dropAgyConversation(dir, sessionKey, resumeID, b.logger) {
				resumeID = ""
				storedID = ""
				needReset = false
			}
		}

		msg := injectSessionContexts(userMessage, opts, resumeID != "")
		if resumeID == "" && opts.FreshSessionContext == "" && opts.RecentMessagesContext != "" {
			msg = injectRecentMessagesContext(msg, opts.RecentMessagesContext)
		}
		if resumeID != "" && agyResumeExtraChanged(readAgyConversationExtra(dir, resumeID), extra) {
			msg = agyResumeExtraNotice(extra) + msg
		}

		managed := map[string]string{agyMCPConfigPath(dir): mcpConfig}
		for p, content := range rulesFiles {
			managed[p] = content
		}
		var ephemeral []string
		if defPath != "" {
			managed[defPath] = defContent
			ephemeral = append(ephemeral, defPath)
		}
		release, err := holdAgyWorkspace(ctx, dir, opts.PromptGeneration, managed, ephemeral...)
		if err != nil {
			return nil, fmt.Errorf("prepare agy workspace: %w", err)
		}

		newSess, err := b.spawnSession(agent, poolKey, sessionKey, bin, dir, fp, mcpConfig, resumeID, agentName, opts, release)
		if err != nil {
			release()
			return nil, err
		}

		b.sessMu.Lock()
		if existing := b.sessions[poolKey]; existing != nil && existing.healthy(fp) {
			b.sessMu.Unlock()
			newSess.close()
			newSess.awaitDead(2 * time.Second)
			continue
		}
		b.sessions[poolKey] = newSess
		b.sessMu.Unlock()
		if keyed {
			b.evictExcessIdleKeyed(agent.ID, poolKey)
		}

		ch, err := newSess.startTurn(ctx, msg, extra)
		if err != nil {
			b.sessMu.Lock()
			if b.sessions[poolKey] == newSess {
				delete(b.sessions, poolKey)
			}
			b.sessMu.Unlock()
			newSess.close()
			return nil, err
		}
		return ch, nil
	}

	return nil, fmt.Errorf("agy persistent session unavailable after retry")
}

func (b *AgyBackend) spawnSession(agent *Agent, poolKey, sessionKey, bin, dir, fp, mcpConfig, resumeID, agentName string, opts ChatOptions, release func()) (*agyPersistentSession, error) {
	procCtx, procCancel := context.WithCancel(context.Background())
	fail := func(err error) (*agyPersistentSession, error) {
		procCancel()
		return nil, err
	}

	cmd := exec.CommandContext(procCtx, bin, buildAgyArgs(resumeID, agent, agentName)...)
	cmd.Env = appendKojoTurnEnv(filterEnv(agyEnvStrip, agent.ID, dir), opts)
	cmd.Dir = dir
	cmd.WaitDelay = 10 * time.Second

	var stderrBuf bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderrBuf, limit: 4096}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(fmt.Errorf("stdout pipe: %w", err))
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fail(fmt.Errorf("stdin pipe: %w", err))
	}

	s := &agyPersistentSession{
		b:              b,
		agentID:        agent.ID,
		poolKey:        poolKey,
		sessionKey:     sessionKey,
		keyed:          sessionKey != "",
		dir:            dir,
		logger:         b.logger,
		fingerprint:    fp,
		mcpConfig:      mcpConfig,
		resumeID:       resumeID,
		conversationID: resumeID,
		procCtx:        procCtx,
		procCancel:     procCancel,
		cmd:            cmd,
		stdinW:         &agyStdinWriter{w: stdinPipe},
		stderr:         &stderrBuf,
		release:        release,
		identReady:     make(chan struct{}),
		state:          sessIdle,
		lastActivity:   time.Now(),
	}
	cmd.Cancel = func() error {
		s.forceKill()
		return nil
	}

	if err := cmd.Start(); err != nil {
		close(s.identReady)
		return fail(fmt.Errorf("start agy: %w", err))
	}

	ident := proctree.Identify(cmd.Process.Pid)
	s.identMu.Lock()
	s.ident = ident
	s.identMu.Unlock()
	close(s.identReady)

	go s.readLoop(stdout)
	b.logger.Info("agy persistent session spawned", "agent", agent.ID, "resume", resumeID != "")
	return s, nil
}

func (s *agyPersistentSession) startTurn(ctx context.Context, userMessage, extra string) (<-chan ChatEvent, error) {
	line, err := agyUserMessageLine(userMessage)
	if err != nil {
		return nil, fmt.Errorf("encode prompt: %w", err)
	}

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
	sink := make(chan ChatEvent, 64)
	done := make(chan struct{})
	thoughts := newAgyThoughtReader(s.logger)
	s.state = sessInTurn
	s.unsolicited = false
	s.turnAborted = false
	s.turnSink = sink
	s.turnCtx = ctx
	s.turnExtra = extra
	s.turnDone = done
	s.turnCount++
	s.thoughts = thoughts
	s.lastActivity = time.Now()
	s.acc = newAgyTurnAccumulator(s.logger, s.conversationID, func(e ChatEvent) bool {
		return sessionSend(ctx, sink, e)
	}, nil, thoughts.Lookup)
	s.mu.Unlock()

	if err := s.stdinW.writeLine(line); err != nil {
		// Single-writer rule: onEOF closes turnSink once the process exits.
		s.close()
		return nil, err
	}

	// agy has no non-destructive interrupt protocol over stream-json:
	// cancelling the turn context terminates this process tree; onEOF emits
	// the partial cancel done event and the next turn respawns with --conversation.
	go func() {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			if s.turnDone != done || s.state != sessInTurn {
				s.mu.Unlock()
				return
			}
			s.turnAborted = true
			s.closing = true
			s.mu.Unlock()

			s.b.sessMu.Lock()
			if s.b.sessions[s.pk()] == s {
				delete(s.b.sessions, s.pk())
			}
			s.b.sessMu.Unlock()

			s.stdinW.close()
			s.forceKill()
		case <-done:
		}
	}()

	return sink, nil
}

// isAgyTurnOpeningEvent reports whether an event arriving while the session is
// idle represents model output that should open an unsolicited turn.
func isAgyTurnOpeningEvent(ev agyStreamEvent) bool {
	switch ev.Event {
	case "step_update":
		if ev.StepUpdate == nil {
			return false
		}
		switch ev.StepUpdate.StepType {
		case "agent_response", "tool":
			return true
		default:
			return false
		}
	case "result":
		return ev.Result != nil && ev.Result.Response != ""
	default:
		return false
	}
}

func (s *agyPersistentSession) openUnsolicitedLocked() {
	if s.keyed {
		// Never leak a thread's unsolicited output into the main chat transcript.
		return
	}
	handler := s.b.backgroundHandler()
	if handler == nil {
		return
	}
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	sink := make(chan ChatEvent, 64)
	done := make(chan struct{})
	thoughts := newAgyThoughtReader(s.logger)
	s.state = sessInTurn
	s.unsolicited = true
	s.turnAborted = false
	s.turnSink = sink
	s.turnCtx = context.Background()
	s.turnExtra = ""
	s.turnDone = done
	s.turnCount++
	s.thoughts = thoughts
	s.lastActivity = time.Now()
	s.acc = newAgyTurnAccumulator(s.logger, s.conversationID, func(e ChatEvent) bool {
		return sessionSend(context.Background(), sink, e)
	}, nil, thoughts.Lookup)

	abort := func() {
		s.mu.Lock()
		if s.turnDone != done || s.state != sessInTurn {
			s.mu.Unlock()
			return
		}
		s.turnAborted = true
		s.closing = true
		s.mu.Unlock()
		s.b.sessMu.Lock()
		if s.b.sessions[s.pk()] == s {
			delete(s.b.sessions, s.pk())
		}
		s.b.sessMu.Unlock()
		s.stdinW.close()
		s.forceKill()
	}
	go handler(s.agentID, sink, nil, abort)
}

func (s *agyPersistentSession) readLoop(stdout io.Reader) {
	scanner := newSkippingLineScanner(stdout)
	loggedSkips := 0
	for scanner.Scan() {
		if n := scanner.Skipped(); n > loggedSkips {
			s.logger.Warn("agy stream: dropped oversized JSONL line(s)", "dropped", n-loggedSkips)
			loggedSkips = n
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		// Capture conversation_id even on idle init lines before routing.
		var ev agyStreamEvent
		parsed := false
		if line[0] == '{' {
			if err := json.Unmarshal(line, &ev); err == nil {
				parsed = true
			} else {
				s.logger.Debug("agy parse line", "err", err, "line", string(line))
				continue
			}
		}

		s.mu.Lock()
		if parsed {
			if ev.ConversationID != "" {
				s.conversationID = ev.ConversationID
			} else if ev.StepUpdate != nil && ev.StepUpdate.ConversationID != "" {
				s.conversationID = ev.StepUpdate.ConversationID
			} else if ev.Result != nil && ev.Result.ConversationID != "" {
				s.conversationID = ev.Result.ConversationID
			}
		}
		if s.state != sessInTurn {
			if !parsed || !isAgyTurnOpeningEvent(ev) {
				s.lastActivity = time.Now()
				s.mu.Unlock()
				continue
			}
			s.openUnsolicitedLocked()
		}
		acc := s.acc
		s.lastActivity = time.Now()
		s.mu.Unlock()

		if acc == nil {
			continue
		}

		var isResult, ok bool
		if parsed {
			isResult, ok = acc.feedEvent(ev)
		} else {
			isResult, ok = acc.feedRawLine(line)
		}
		if !ok {
			// Consumer cancelled mid-stream: terminate the process tree and let
			// onEOF deliver the partial cancel done event.
			s.mu.Lock()
			s.turnAborted = true
			s.closing = true
			s.mu.Unlock()
			s.b.sessMu.Lock()
			if s.b.sessions[s.pk()] == s {
				delete(s.b.sessions, s.pk())
			}
			s.b.sessMu.Unlock()
			s.stdinW.close()
			s.forceKill()
			break
		}
		if isResult {
			s.completeTurn()
		}
	}
	if n := scanner.Skipped(); n > loggedSkips {
		s.logger.Warn("agy stream: dropped oversized JSONL line(s) at stream end", "dropped", n-loggedSkips)
	}
	if err := scanner.Err(); err != nil {
		s.logger.Error("agy stream: read loop terminated by error", "err", err)
	}
	s.onEOF()
}

func (s *agyPersistentSession) turnUsage(res *agyStreamResult) *Usage {
	if res.resultUsage != nil {
		s.mu.Lock()
		prev := s.prevResultUsage
		s.prevResultUsage = *res.resultUsage
		s.mu.Unlock()
		if res.usedStepUsage {
			return res.usage
		}
		delta := &Usage{
			InputTokens:          res.resultUsage.InputTokens - prev.InputTokens,
			OutputTokens:         res.resultUsage.OutputTokens - prev.OutputTokens,
			CacheReadInputTokens: res.resultUsage.CacheReadInputTokens - prev.CacheReadInputTokens,
		}
		if delta.InputTokens < 0 || delta.OutputTokens < 0 || delta.CacheReadInputTokens < 0 {
			return res.usage
		}
		return delta
	}
	return res.usage
}

func (s *agyPersistentSession) completeTurn() {
	s.mu.Lock()
	acc := s.acc
	thoughts := s.thoughts
	sink := s.turnSink
	done := s.turnDone
	turnCtx := s.turnCtx
	extra := s.turnExtra
	unsolicited := s.unsolicited
	turnAborted := s.turnAborted
	turnCount := s.turnCount
	closeAfter := s.closeAfterTurn
	s.acc = nil
	s.thoughts = nil
	s.turnSink = nil
	s.turnCtx = nil
	s.turnExtra = ""
	s.turnDone = nil
	s.unsolicited = false
	s.turnAborted = false
	s.closeAfterTurn = false
	s.state = sessIdle
	s.lastActivity = time.Now()
	if !closeAfter && !s.closing {
		if !s.armReapLocked() {
			s.closing = true
			closeAfter = true
		}
	}
	s.mu.Unlock()

	if thoughts != nil {
		thoughts.Close()
	}
	if acc == nil || sink == nil {
		if done != nil {
			close(done)
		}
		if closeAfter {
			s.evictAndClose()
		}
		return
	}

	res := acc.finalize(false)
	usage := s.turnUsage(res)

	if res.conversationID != "" {
		s.mu.Lock()
		s.conversationID = res.conversationID
		s.mu.Unlock()
		recordAgyConversation(s.dir, res.conversationID, s.logger)
	}

	if res.errorSuperseded {
		if found, ok := agyTranscriptHasErrorAfter(agyTranscriptPath(res.conversationID), res.lastResponseDone); found || !ok {
			res.errorSuperseded = false
		}
	}

	if turnAborted || res.cancelled || (turnCtx != nil && turnCtx.Err() != nil) {
		msg := newAssistantMessage()
		msg.Content = cleanAgyContent(res.text)
		msg.Thinking = res.thinking
		msg.ToolUses = res.toolUses
		msg.Usage = usage
		errMsg := ErrMsgCancelled
		if turnCtx != nil && turnCtx.Err() == context.DeadlineExceeded {
			errMsg = ErrMsgTimeout
		}
		sessionSend(context.Background(), sink, ChatEvent{Type: "done", Message: msg, Usage: usage, ErrorMessage: errMsg})
		close(sink)
		if done != nil {
			close(done)
		}
		if closeAfter {
			s.evictAndClose()
		}
		return
	}

	processError := classifyAgyError(res, nil, "")
	if res.errorSuperseded && processError == "" {
		s.logger.Info("agy: ignored error status superseded by a later response",
			"agent", s.agentID, "err", res.errorMessage)
	}
	if len(res.deniedActions) > 0 {
		s.logger.Warn("agy: tool permission denied",
			"agent", s.agentID, "actions", res.deniedActions, "status", res.status)
	}
	if processError != "" {
		s.logger.Warn("agy turn failed", "agent", s.agentID, "err", processError)
	}

	staleDrop := false
	if s.resumeID != "" && turnCount == 1 && res.text == "" && processError != "" && isAgyStaleConversationError(processError) {
		_ = os.Remove(agyConversationRefPath(s.dir, s.sessionKey))
		s.logger.Info("agy: dropped stale conversation id after resume failure",
			"agent", s.agentID, "staleId", s.resumeID)
		staleDrop = true
	}

	if processError != "" && res.text == "" {
		sessionSend(turnCtx, sink, ChatEvent{Type: "error", ErrorMessage: processError})
		close(sink)
		if done != nil {
			close(done)
		}
		if staleDrop || closeAfter {
			s.evictAndClose()
		}
		return
	}

	if unsolicited && cleanAgyContent(res.text) == "" && len(res.toolUses) == 0 {
		close(sink)
		if done != nil {
			close(done)
		}
		if closeAfter {
			s.evictAndClose()
		}
		return
	}

	if res.conversationID != "" {
		if readAgyConversationID(s.dir, s.sessionKey) != res.conversationID {
			writeAgyConversationID(s.dir, s.sessionKey, res.conversationID, s.logger)
		}
		if !unsolicited {
			writeAgyConversationExtra(s.dir, res.conversationID, extra, s.logger)
		}
	}

	msg := assembleAssistantMessage(cleanAgyContent(res.text), res.thinking, res.toolUses, usage)
	sessionSend(turnCtx, sink, ChatEvent{Type: "done", Message: msg, Usage: usage, ErrorMessage: processError})
	close(sink)
	if done != nil {
		close(done)
	}
	if closeAfter {
		s.evictAndClose()
	}
}

func (s *agyPersistentSession) evictAndClose() {
	s.b.sessMu.Lock()
	if s.b.sessions[s.pk()] == s {
		delete(s.b.sessions, s.pk())
	}
	s.b.sessMu.Unlock()
	s.close()
}

func (s *agyPersistentSession) onEOF() {
	var waitErr error
	if s.cmd != nil {
		waitErr = s.cmd.Wait()
	}
	s.awaitKill()
	if s.procCancel != nil {
		s.procCancel()
	}
	if s.release != nil {
		s.release()
	}

	stderr := ""
	if s.stderr != nil {
		stderr = strings.TrimSpace(s.stderr.String())
	}
	s.logger.Info("agy persistent session exited",
		"agent", s.agentID,
		"stderr", headRunes(stderr, 300))

	s.mu.Lock()
	acc := s.acc
	thoughts := s.thoughts
	sink := s.turnSink
	done := s.turnDone
	turnCtx := s.turnCtx
	extra := s.turnExtra
	turnAborted := s.turnAborted
	turnCount := s.turnCount
	s.acc = nil
	s.thoughts = nil
	s.turnSink = nil
	s.turnCtx = nil
	s.turnExtra = ""
	s.turnDone = nil
	s.turnAborted = false
	s.state = sessDead
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	s.mu.Unlock()

	if thoughts != nil {
		thoughts.Close()
	}

	if sink != nil {
		var res *agyStreamResult
		if acc != nil {
			res = acc.finalize(false)
		} else {
			res = &agyStreamResult{}
		}
		if res.conversationID != "" {
			recordAgyConversation(s.dir, res.conversationID, s.logger)
		}
		if turnAborted || res.cancelled || (turnCtx != nil && turnCtx.Err() != nil) {
			usage := s.turnUsage(res)
			msg := newAssistantMessage()
			msg.Content = cleanAgyContent(res.text)
			msg.Thinking = res.thinking
			msg.ToolUses = res.toolUses
			msg.Usage = usage
			errMsg := ErrMsgCancelled
			if turnCtx != nil && turnCtx.Err() == context.DeadlineExceeded {
				errMsg = ErrMsgTimeout
			}
			sessionSend(context.Background(), sink, ChatEvent{Type: "done", Message: msg, Usage: usage, ErrorMessage: errMsg})
		} else {
			if res.errorSuperseded {
				if found, ok := agyTranscriptHasErrorAfter(agyTranscriptPath(res.conversationID), res.lastResponseDone); found || !ok {
					res.errorSuperseded = false
				}
			}
			processError := classifyAgyError(res, waitErr, stderr)
			if processError != "" {
				s.logger.Warn("agy turn failed", "agent", s.agentID, "err", processError,
					"waitErr", waitErr, "stderr", stderr)
			}
			if s.resumeID != "" && turnCount == 1 && res.text == "" && processError != "" && isAgyStaleConversationError(processError) {
				_ = os.Remove(agyConversationRefPath(s.dir, s.sessionKey))
				s.logger.Info("agy: dropped stale conversation id after resume failure",
					"agent", s.agentID, "staleId", s.resumeID)
			}
			if processError != "" && res.text == "" {
				sessionSend(turnCtx, sink, ChatEvent{Type: "error", ErrorMessage: processError})
			} else {
				usage := s.turnUsage(res)
				if res.conversationID != "" {
					if readAgyConversationID(s.dir, s.sessionKey) != res.conversationID {
						writeAgyConversationID(s.dir, s.sessionKey, res.conversationID, s.logger)
					}
					writeAgyConversationExtra(s.dir, res.conversationID, extra, s.logger)
				}
				msg := assembleAssistantMessage(cleanAgyContent(res.text), res.thinking, res.toolUses, usage)
				sessionSend(turnCtx, sink, ChatEvent{Type: "done", Message: msg, Usage: usage, ErrorMessage: processError})
			}
		}
		close(sink)
	}
	if done != nil {
		close(done)
	}

	s.b.sessMu.Lock()
	if s.b.sessions[s.pk()] == s {
		delete(s.b.sessions, s.pk())
	}
	s.b.sessMu.Unlock()
}

// CloseSession terminates any live persistent agy processes (main and keyed)
// for agentID.
func (b *AgyBackend) CloseSession(agentID string) {
	b.sessMu.Lock()
	var list []*agyPersistentSession
	for pk, s := range b.sessions {
		if s.agentID == agentID {
			list = append(list, s)
			delete(b.sessions, pk)
		}
	}
	b.sessMu.Unlock()
	for _, s := range list {
		s.close()
	}
}

func closeAgySessionsSync(sessions []*agyPersistentSession) {
	var wg sync.WaitGroup
	for _, sess := range sessions {
		wg.Add(1)
		go func(sess *agyPersistentSession) {
			defer wg.Done()
			go sess.close()
			sess.awaitDead(agyCloseGrace)
			if !sess.isDead() {
				sess.logger.Warn("agy persistent session survived sync close grace; force-killing", "agent", sess.agentID)
				sess.forceKill()
				sess.awaitDead(3 * time.Second)
			}
		}(sess)
	}
	wg.Wait()
}

// CloseSessionSync terminates agentID's persistent agy processes (main and
// keyed) and waits (bounded) for them to exit so subsequent destructive
// session operations cannot race a live process.
func (b *AgyBackend) CloseSessionSync(agentID string) {
	b.sessMu.Lock()
	var list []*agyPersistentSession
	for pk, s := range b.sessions {
		if s.agentID == agentID {
			list = append(list, s)
			delete(b.sessions, pk)
		}
	}
	b.sessMu.Unlock()
	if len(list) > 0 {
		closeAgySessionsSync(list)
	}
}

// CloseKeyedSessionSync terminates the keyed persistent agy process for
// (agentID, sessionKey), if any, and waits for it to exit.
func (b *AgyBackend) CloseKeyedSessionSync(agentID, sessionKey string) {
	if sessionKey == "" {
		return
	}
	pk := keyedPoolKey(agentID, sessionKey)
	b.sessMu.Lock()
	sess := b.sessions[pk]
	delete(b.sessions, pk)
	b.sessMu.Unlock()
	if sess != nil {
		closeAgySessionsSync([]*agyPersistentSession{sess})
	}
}

// HasKeyedSession reports whether a keyed persistent agy process is pooled for
// (agentID, sessionKey).
func (b *AgyBackend) HasKeyedSession(agentID, sessionKey string) bool {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	return b.sessions[keyedPoolKey(agentID, sessionKey)] != nil
}

// setKeyedIdleTimeout updates the agent's thread idle timeout and reschedules
// (or closes) any idle keyed agy sessions.
func (b *AgyBackend) setKeyedIdleTimeout(a *Agent) {
	if !b.threadIdle.record(a, true) {
		return
	}
	newTimeout := b.threadIdle.get(a.ID)
	b.sessMu.Lock()
	var toClose []*agyPersistentSession
	for pk, s := range b.sessions {
		if !s.keyed || s.agentID != a.ID {
			continue
		}
		s.mu.Lock()
		if s.state != sessIdle || s.closing {
			s.mu.Unlock()
			continue
		}
		if newTimeout <= 0 {
			s.closing = true
			if s.reapTimer != nil {
				s.reapTimer.Stop()
				s.reapTimer = nil
			}
			s.mu.Unlock()
			delete(b.sessions, pk)
			toClose = append(toClose, s)
			continue
		}
		rem := time.Until(s.lastActivity.Add(newTimeout))
		if rem <= 0 {
			s.closing = true
			if s.reapTimer != nil {
				s.reapTimer.Stop()
				s.reapTimer = nil
			}
			s.mu.Unlock()
			delete(b.sessions, pk)
			toClose = append(toClose, s)
			continue
		}
		s.armReapWithLocked(rem)
		s.mu.Unlock()
	}
	b.sessMu.Unlock()
	for _, s := range toClose {
		s.close()
	}
}

// evictExcessIdleKeyed closes the oldest idle keyed agy sessions for agentID
// when their count exceeds maxIdleKeyedSessionsPerAgent.
func (b *AgyBackend) evictExcessIdleKeyed(agentID, keepPoolKey string) {
	capN := maxIdleKeyedSessionsPerAgent
	if capN <= 0 {
		return
	}
	limit := capN - 1
	if limit < 0 {
		limit = 0
	}
	type idleItem struct {
		pk   string
		s    *agyPersistentSession
		last time.Time
	}
	b.sessMu.Lock()
	var idle []idleItem
	for pk, s := range b.sessions {
		if !s.keyed || s.agentID != agentID || pk == keepPoolKey {
			continue
		}
		s.mu.Lock()
		if s.state == sessIdle && !s.closing {
			idle = append(idle, idleItem{pk: pk, s: s, last: s.lastActivity})
		}
		s.mu.Unlock()
	}
	var toClose []*agyPersistentSession
	for len(idle) > limit {
		oldestIdx := 0
		for i := 1; i < len(idle); i++ {
			if idle[i].last.Before(idle[oldestIdx].last) {
				oldestIdx = i
			}
		}
		victim := idle[oldestIdx]
		idle = append(idle[:oldestIdx], idle[oldestIdx+1:]...)
		victim.s.mu.Lock()
		if victim.s.state == sessIdle && !victim.s.closing {
			victim.s.closing = true
			if victim.s.reapTimer != nil {
				victim.s.reapTimer.Stop()
				victim.s.reapTimer = nil
			}
			victim.s.mu.Unlock()
			delete(b.sessions, victim.pk)
			toClose = append(toClose, victim.s)
		} else {
			victim.s.mu.Unlock()
		}
	}
	b.sessMu.Unlock()
	for _, s := range toClose {
		s.close()
	}
}

// CloseSessionAfterTurn closes agentID's persistent agy sessions immediately
// if idle, or marks active ones to close right after their current turn ends.
func (b *AgyBackend) CloseSessionAfterTurn(agentID string) {
	b.sessMu.Lock()
	var toClose []*agyPersistentSession
	for pk, sess := range b.sessions {
		if sess.agentID != agentID {
			continue
		}
		sess.mu.Lock()
		if sess.state == sessInTurn {
			sess.closeAfterTurn = true
			sess.mu.Unlock()
			continue
		}
		sess.closing = true
		sess.mu.Unlock()
		delete(b.sessions, pk)
		toClose = append(toClose, sess)
	}
	b.sessMu.Unlock()
	if len(toClose) > 0 {
		closeAgySessionsSync(toClose)
	}
}

// CloseAllSessions terminates every live persistent agy process.
func (b *AgyBackend) CloseAllSessions() {
	b.sessMu.Lock()
	sessions := make([]*agyPersistentSession, 0, len(b.sessions))
	for id, s := range b.sessions {
		sessions = append(sessions, s)
		delete(b.sessions, id)
	}
	b.sessMu.Unlock()
	for _, s := range sessions {
		s.close()
	}
}

// CloseAllSessionsSync terminates every live persistent agy process and waits
// (bounded) for them to exit.
func (b *AgyBackend) CloseAllSessionsSync() {
	b.sessMu.Lock()
	sessions := make([]*agyPersistentSession, 0, len(b.sessions))
	for id, s := range b.sessions {
		sessions = append(sessions, s)
		delete(b.sessions, id)
	}
	b.sessMu.Unlock()
	closeAgySessionsSync(sessions)
}

// HasLiveSession reports whether a persistent agy process is pooled for agentID.
func (b *AgyBackend) HasLiveSession(agentID string) bool {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	return b.sessions[agentID] != nil
}

// SessionInTurn reports whether agentID's persistent agy session is currently
// running a turn.
func (b *AgyBackend) SessionInTurn(agentID string) bool {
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

// Manager helpers mirroring claude_session.go.
func (m *Manager) closeAgySession(agentID string) {
	if ab, ok := m.backends[ToolGeminiAgy].(*AgyBackend); ok {
		ab.CloseSession(agentID)
	}
}

func (m *Manager) closeAgySessionSync(agentID string) {
	if ab, ok := m.backends[ToolGeminiAgy].(*AgyBackend); ok {
		ab.CloseSessionSync(agentID)
	}
}

// CloseAgySession terminates the agent's persistent agy process, if any.
func (m *Manager) CloseAgySession(agentID string) { m.closeAgySession(agentID) }

// CloseAgySessionSync terminates the agent's persistent agy process and waits
// (bounded) for it to exit.
func (m *Manager) CloseAgySessionSync(agentID string) { m.closeAgySessionSync(agentID) }

// CloseAgySessionAfterTurn closes the agent's persistent agy process now if
// idle, or right after its current turn ends.
func (m *Manager) CloseAgySessionAfterTurn(agentID string) {
	if ab, ok := m.backends[ToolGeminiAgy].(*AgyBackend); ok {
		ab.CloseSessionAfterTurn(agentID)
	}
}

// CloseAllAgySessions terminates all persistent agy processes.
func (m *Manager) CloseAllAgySessions() {
	if ab, ok := m.backends[ToolGeminiAgy].(*AgyBackend); ok {
		ab.CloseAllSessions()
	}
}

// CloseAllAgySessionsSync terminates all persistent agy processes and waits
// (bounded) for them to exit.
func (m *Manager) CloseAllAgySessionsSync() {
	if ab, ok := m.backends[ToolGeminiAgy].(*AgyBackend); ok {
		ab.CloseAllSessionsSync()
	}
}
