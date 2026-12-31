package agent

import (
	"bufio"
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
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/loppo-llc/kojo/internal/atomicfile"
	"github.com/loppo-llc/kojo/internal/proctree"
)

// piSessionIdleTimeout is how long an idle persistent Pi RPC process may sit
// before its stdin is closed and it exits. Matches claude / agy.
var piSessionIdleTimeout = sessionIdleTimeout

// piCloseGrace bounds how long a closing Pi RPC process gets to exit cleanly
// after stdin EOF before we escalate to killing its descendant tree.
var piCloseGrace = 5 * time.Second

// piStdinWriter guards JSONL command writes to a Pi RPC process's stdin pipe.
type piStdinWriter struct {
	mu     sync.Mutex
	w      io.WriteCloser
	closed bool
}

func (s *piStdinWriter) writeLine(line []byte) error {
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

func (s *piStdinWriter) writeCommand(cmd map[string]any) error {
	b, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	return s.writeLine(append(b, '\n'))
}

func (s *piStdinWriter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	_ = s.w.Close()
}

// piSessionFingerprint hashes the process-lifetime inputs for a persistent
// Pi RPC process. Changes to any of these respawn the process cleanly while
// resuming the exact same .jsonl session file.
func piSessionFingerprint(bin, provider, model, effort, upstreamURL, apiKey, systemPrompt, mcpJSON, skillsFP string, maxOutputTokens int) string {
	h := sha256.New()
	for _, s := range []string{
		bin,
		provider,
		model,
		effort,
		upstreamURL,
		piHashString(apiKey),
		piHashString(systemPrompt),
		piHashString(mcpJSON),
		skillsFP,
		fmt.Sprintf("%d", maxOutputTokens),
	} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// piPersistentSession owns one live `pi --mode rpc` process (plus its loopback
// HTTP relay and Unix shell wrapper) for an agent's main chat.
type piPersistentSession struct {
	b           *PiBackend
	agentID     string
	poolKey     string
	sessionKey  string
	keyed       bool
	dir         string
	home        string
	cfgDir      string // per-keyed-session isolated config dir (cleaned up on exit)
	logger      *slog.Logger
	fingerprint string
	provider    string
	model       string

	relay       *piLocalRelay
	relayCancel context.CancelFunc
	shellDir    string

	procCtx    context.Context
	procCancel context.CancelFunc
	cmd        *exec.Cmd
	stdinW     *piStdinWriter
	stderr     *bytes.Buffer

	identMu    sync.Mutex
	killOnce   sync.Once
	ident      proctree.Ident
	killed     chan struct{}
	identReady chan struct{}

	mu           sync.Mutex
	state        sessionState
	closing      bool
	sessionFile  string
	lastActivity time.Time
	reapTimer    *time.Timer

	// active turn (guarded by mu)
	acc             *piTurnAccumulator
	turnSink        chan ChatEvent
	turnCtx         context.Context
	turnAborted     bool
	turnDone        chan struct{}
	pendingPromptID string
}

func (s *piPersistentSession) awaitKill() {
	s.identMu.Lock()
	killed := s.killed
	s.identMu.Unlock()
	if killed != nil {
		<-killed
	}
}

func (s *piPersistentSession) forceKill() {
	if s.procCancel != nil {
		s.procCancel()
	}
	if s.cmd == nil || s.cmd.Process == nil {
		return
	}
	s.killOnce.Do(func() {
		if s.identReady != nil {
			<-s.identReady
		}
		s.identMu.Lock()
		ident := s.ident
		killed := s.killed
		s.identMu.Unlock()
		defer func() {
			if killed != nil {
				close(killed)
			}
		}()
		proctree.KillTreeIdent(s.cmd.Process.Pid, ident, piCloseGrace)
	})
}

func (s *piPersistentSession) pk() string {
	if s.poolKey != "" {
		return s.poolKey
	}
	return s.agentID
}

func (s *piPersistentSession) effectiveIdleTimeout() time.Duration {
	if s.keyed {
		if s.b != nil {
			return s.b.threadIdle.get(s.agentID)
		}
		return defaultThreadIdleTimeout
	}
	return piSessionIdleTimeout
}

func (s *piPersistentSession) cleanupResources() {
	if s.relayCancel != nil {
		s.relayCancel()
	}
	if s.relay != nil {
		s.relay.Close()
	}
	if s.shellDir != "" {
		reapPiShellDir(s.home, s.shellDir, s.logger)
	}
	if s.keyed && s.cfgDir != "" {
		_ = os.RemoveAll(s.cfgDir)
	}
}

func (s *piPersistentSession) resetReapTimerLocked() bool {
	return s.resetReapTimerWithLocked(s.effectiveIdleTimeout())
}

func (s *piPersistentSession) resetReapTimerWithLocked(timeout time.Duration) bool {
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	if s.closing {
		return true
	}
	if timeout <= 0 {
		// For main sessions piSessionIdleTimeout<=0 disables reaping; for keyed
		// sessions timeout==0 means ThreadIdleMinutes==-1 (close after turn).
		return !s.keyed
	}
	s.reapTimer = time.AfterFunc(timeout, func() {
		s.mu.Lock()
		idle := s.state == sessIdle && !s.closing
		s.mu.Unlock()
		if !idle {
			return
		}
		s.logger.Info("pi: idle persistent session reaped", "agent", s.agentID, "keyed", s.keyed)
		s.b.evictSession(s.pk(), s)
		s.closeAsync()
	})
	return true
}

func (s *piPersistentSession) closeAsync() {
	s.mu.Lock()
	if s.closing {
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
	go func() {
		select {
		case <-s.killed:
		case <-time.After(piCloseGrace):
			s.forceKill()
		}
	}()
}

func (s *piPersistentSession) closeSync() {
	s.closeAsync()
	s.awaitKill()
}

func (b *PiBackend) evictSession(poolKey string, target *piPersistentSession) {
	b.sessMu.Lock()
	if b.sessions[poolKey] == target {
		delete(b.sessions, poolKey)
	}
	b.sessMu.Unlock()
}

func (b *PiBackend) spawnPersistentSession(agent *Agent, poolKey, sessionKey string, target *piResolvedTarget, systemPrompt string, opts ChatOptions, bin string, prefixArgs []string, resumeFile, fp string) (*piPersistentSession, error) {
	dir := agentDir(agent.ID)
	home := piHome(dir)
	if err := ensurePiHome(home); err != nil {
		return nil, fmt.Errorf("prepare pi home: %w", err)
	}
	keyed := sessionKey != ""
	var cfgDir string
	if keyed {
		var err error
		cfgDir, err = piNewTurnAgentDir(home)
		if err != nil {
			return nil, fmt.Errorf("pi: create keyed agent dir: %w", err)
		}
	} else {
		cfgDir = piMainAgentDir(home)
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			return nil, fmt.Errorf("pi: create main agent dir: %w", err)
		}
	}

	relayCtx, relayCancel := context.WithCancel(context.Background())
	relay, err := startPiRelay(relayCtx, target.relayKind, target.upstreamURL, target.apiKey, target.localOnly)
	if err != nil {
		relayCancel()
		if keyed {
			_ = os.RemoveAll(cfgDir)
		}
		return nil, err
	}

	var shellDir, shellPath string
	if runtime.GOOS != "windows" {
		shellDir = newPiChatShellDir(home)
		if sw, serr := writePiShellWrapper(home, shellDir, nil); serr == nil {
			shellPath = sw
		} else {
			shellDir = ""
			b.logger.Warn("pi: failed to write persistent shell wrapper", "agent", agent.ID, "err", serr)
		}
	}

	failCleanup := func() {
		relayCancel()
		relay.Close()
		if shellDir != "" {
			reapPiShellDir(home, shellDir, b.logger)
		}
		if keyed {
			_ = os.RemoveAll(cfgDir)
		}
	}

	modelsBytes, err := buildPiModelsJSON(target, relay.URL)
	if err != nil {
		failCleanup()
		return nil, fmt.Errorf("pi: build models.json: %w", err)
	}
	if err := atomicfile.WriteBytes(filepath.Join(cfgDir, "models.json"), modelsBytes, 0o600); err != nil {
		failCleanup()
		return nil, fmt.Errorf("pi: write models.json: %w", err)
	}

	settingsBytes, err := buildPiSettingsJSON(shellPath)
	if err != nil {
		failCleanup()
		return nil, fmt.Errorf("pi: build settings.json: %w", err)
	}
	if err := atomicfile.WriteBytes(filepath.Join(cfgDir, "settings.json"), settingsBytes, 0o600); err != nil {
		failCleanup()
		return nil, fmt.Errorf("pi: write settings.json: %w", err)
	}

	mcpBytes, err := buildPiMCPJSON(opts.MCPServers)
	if err != nil {
		failCleanup()
		return nil, fmt.Errorf("pi: build mcp.json: %w", err)
	}
	hasMCP := len(mcpBytes) > 0
	mcpPath := filepath.Join(cfgDir, "mcp.json")
	if hasMCP {
		if err := atomicfile.WriteBytes(mcpPath, mcpBytes, 0o600); err != nil {
			failCleanup()
			return nil, fmt.Errorf("pi: write mcp.json: %w", err)
		}
	} else {
		_ = os.Remove(mcpPath)
	}

	sysPromptFile := ""
	if strings.TrimSpace(systemPrompt) != "" {
		sysPromptFile = filepath.Join(cfgDir, "system.md")
		if err := atomicfile.WriteBytes(sysPromptFile, []byte(systemPrompt), 0o600); err != nil {
			failCleanup()
			return nil, fmt.Errorf("pi: write system prompt: %w", err)
		}
	}

	args := buildPiRPCArgs(prefixArgs, cfgDir, piSessionsDir(home), resumeFile, sysPromptFile, piSkillsDir(dir), hasMCP, target.modelRef, target.effort, false)
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = piCommandEnv(agent.ID, dir)
	if keyed {
		cmd.Env = appendKojoTurnEnv(cmd.Env, opts)
	}
	setProcGroup(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		procCancel()
		failCleanup()
		return nil, fmt.Errorf("pi: stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		procCancel()
		failCleanup()
		return nil, fmt.Errorf("pi: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderrBuf, limit: 64 << 10}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		procCancel()
		failCleanup()
		return nil, fmt.Errorf("pi: start persistent process: %w", err)
	}

	sess := &piPersistentSession{
		b:            b,
		agentID:      agent.ID,
		poolKey:      poolKey,
		sessionKey:   sessionKey,
		keyed:        keyed,
		dir:          dir,
		home:         home,
		cfgDir:       cfgDir,
		logger:       b.logger,
		fingerprint:  fp,
		provider:     target.provider,
		model:        target.model,
		relay:        relay,
		relayCancel:  relayCancel,
		shellDir:     shellDir,
		procCtx:      procCtx,
		procCancel:   procCancel,
		cmd:          cmd,
		stdinW:       &piStdinWriter{w: stdinPipe},
		stderr:       &stderrBuf,
		killed:       make(chan struct{}),
		identReady:   make(chan struct{}),
		state:        sessIdle,
		sessionFile:  resumeFile,
		lastActivity: time.Now(),
	}

	sess.identMu.Lock()
	sess.ident = proctree.Identify(cmd.Process.Pid)
	sess.identMu.Unlock()
	close(sess.identReady)

	// Query initial sessionFile right away so even before turn 1 settles we know
	// the .jsonl path Pi opened.
	if resumeFile == "" {
		_ = sess.stdinW.writeCommand(map[string]any{"id": "init-state", "type": "get_state"})
	}

	go sess.readLoop(stdoutPipe)
	return sess, nil
}

func (s *piPersistentSession) readLoop(stdout io.Reader) {
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var rec piRPCRecord
				if json.Unmarshal(trimmed, &rec) == nil {
					s.handleRecord(&rec)
				}
			}
		}
		if err != nil {
			break
		}
	}

	waitErr := s.cmd.Wait()
	s.stdinW.close()
	s.b.evictSession(s.pk(), s)

	s.mu.Lock()
	if s.reapTimer != nil {
		s.reapTimer.Stop()
		s.reapTimer = nil
	}
	sink := s.turnSink
	acc := s.acc
	tctx := s.turnCtx
	aborted := s.turnAborted
	tdone := s.turnDone
	s.turnSink = nil
	s.acc = nil
	s.turnCtx = nil
	s.turnDone = nil
	s.state = sessDead
	s.closing = true
	s.mu.Unlock()

	if sink != nil {
		if aborted || (tctx != nil && tctx.Err() != nil) {
			var content, thinking string
			var tools []ToolUse
			var usage *Usage
			if acc != nil {
				content, thinking, tools, usage = acc.content.String(), acc.thinking.String(), acc.toolUses, acc.finalUsage(time.Now())
			}
			emitCancelDone(context.Background(), sink, content, thinking, tools, usage)
		} else {
			errText := strings.TrimSpace(s.stderr.String())
			if errText == "" && waitErr != nil {
				errText = waitErr.Error()
			}
			if errText == "" {
				errText = "pi process exited unexpectedly"
			}
			sink <- ChatEvent{Type: "error", ErrorMessage: "pi: " + errText}
		}
		close(sink)
	}
	if tdone != nil {
		close(tdone)
	}

	s.cleanupResources()
	s.killOnce.Do(func() {
		close(s.killed)
	})
}

func (s *piPersistentSession) handleRecord(rec *piRPCRecord) {
	if rec.Type == "response" {
		switch rec.Command {
		case "get_state":
			if rec.Success {
				var st struct {
					SessionFile string `json:"sessionFile"`
				}
				if json.Unmarshal(rec.Data, &st) == nil && st.SessionFile != "" {
					s.mu.Lock()
					s.sessionFile = st.SessionFile
					s.mu.Unlock()
					_ = writePiSessionFileFor(s.dir, s.sessionKey, st.SessionFile)
				}
			}
		case "prompt":
			s.mu.Lock()
			matches := rec.ID != "" && rec.ID == s.pendingPromptID
			if matches && !rec.Success {
				errMsg := rec.Error
				if errMsg == "" {
					errMsg = "pi rejected prompt"
				}
				s.finishTurnLocked(errMsg, false)
			} else if matches && rec.Success {
				var d struct {
					Disposition string `json:"disposition"`
				}
				if json.Unmarshal(rec.Data, &d) == nil && d.Disposition == "handled" {
					s.finishTurnLocked("", false)
				}
			}
			s.mu.Unlock()
		}
		return
	}

	s.mu.Lock()
	acc := s.acc
	sink := s.turnSink
	if acc == nil || sink == nil {
		s.mu.Unlock()
		return
	}
	events, settled := acc.handleEvent(rec)
	aborted := s.turnAborted || rec.Aborted
	s.mu.Unlock()

	for _, ev := range events {
		sink <- ev
	}
	if settled {
		s.mu.Lock()
		s.finishTurnLocked("", aborted)
		sf := s.sessionFile
		s.mu.Unlock()
		if sf != "" {
			_ = writePiSessionFileFor(s.dir, s.sessionKey, sf)
		}
	}
}

func (s *piPersistentSession) finishTurnLocked(explicitErr string, aborted bool) {
	sink := s.turnSink
	acc := s.acc
	tctx := s.turnCtx
	tdone := s.turnDone
	s.turnSink = nil
	s.acc = nil
	s.turnCtx = nil
	s.turnDone = nil
	s.turnAborted = false
	s.pendingPromptID = ""
	if s.state == sessInTurn {
		s.state = sessIdle
	}
	s.lastActivity = time.Now()
	if !s.resetReapTimerLocked() {
		go func() {
			s.b.evictSession(s.pk(), s)
			s.closeAsync()
		}()
	}

	if sink != nil {
		if explicitErr != "" {
			sink <- ChatEvent{Type: "error", ErrorMessage: explicitErr}
		} else if aborted || (tctx != nil && tctx.Err() != nil) {
			var content, thinking string
			var tools []ToolUse
			var usage *Usage
			if acc != nil {
				content, thinking, tools, usage = acc.content.String(), acc.thinking.String(), acc.toolUses, acc.finalUsage(time.Now())
			}
			emitCancelDone(context.Background(), sink, content, thinking, tools, usage)
		} else if acc != nil && acc.lastErr != "" && acc.content.Len() == 0 {
			sink <- ChatEvent{Type: "error", ErrorMessage: acc.lastErr}
		} else if acc != nil {
			sink <- acc.doneEvent(time.Now())
		}
		close(sink)
	}
	if tdone != nil {
		close(tdone)
	}
}

func (b *PiBackend) chatViaSession(ctx context.Context, agent *Agent, userMessage string, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
	bin, prefixArgs := resolvePiExec()
	if bin == "" {
		return nil, errors.New("pi (@earendil-works/pi-coding-agent) not found in PATH")
	}
	target, err := b.resolveTarget(agent)
	if err != nil {
		return nil, err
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

	mcpBytes, err := buildPiMCPJSON(opts.MCPServers)
	if err != nil {
		return nil, fmt.Errorf("pi: build mcp.json: %w", err)
	}
	skillsFP := piSkillsFingerprint(piSkillsDir(dir))
	fpPrompt := systemPrompt
	if keyed {
		// Keyed sessions may vary per-turn speaker/header hints inside the
		// system prompt; match process-level config (model/effort/MCP/skills/
		// auth/output-tokens) instead of respawning on prompt text tweaks.
		fpPrompt = ""
	}
	fp := piSessionFingerprint(
		bin, target.provider, target.model, target.effort,
		target.upstreamURL, target.apiKey, fpPrompt, string(mcpBytes),
		skillsFP, target.maxOutputTokens,
	)

	var sess *piPersistentSession
	var stale *piPersistentSession

	b.sessMu.Lock()
	existing := b.sessions[poolKey]
	if existing != nil {
		existing.mu.Lock()
		usable := existing.state == sessIdle && !existing.closing && existing.fingerprint == fp
		if usable {
			existing.state = sessInTurn
			existing.lastActivity = time.Now()
			if existing.reapTimer != nil {
				existing.reapTimer.Stop()
				existing.reapTimer = nil
			}
			sess = existing
		} else {
			stale = existing
			delete(b.sessions, poolKey)
		}
		existing.mu.Unlock()
	}
	b.sessMu.Unlock()

	if stale != nil {
		stale.closeSync()
	}

	resumeFile := readPiSessionFileFor(dir, sessionKey)
	resuming := sess != nil || resumeFile != ""

	userMessage = injectSessionContexts(userMessage, opts, resuming)
	if !resuming && opts.FreshSessionContext == "" && opts.RecentMessagesContext != "" {
		userMessage = injectRecentMessagesContext(userMessage, opts.RecentMessagesContext)
	}

	if sess == nil {
		spawned, serr := b.spawnPersistentSession(agent, poolKey, sessionKey, target, systemPrompt, opts, bin, prefixArgs, resumeFile, fp)
		if serr != nil {
			return nil, serr
		}
		spawned.mu.Lock()
		spawned.state = sessInTurn
		spawned.lastActivity = time.Now()
		spawned.mu.Unlock()
		b.sessMu.Lock()
		if prev := b.sessions[poolKey]; prev != nil {
			go prev.closeAsync()
		}
		b.sessions[poolKey] = spawned
		b.sessMu.Unlock()
		if keyed {
			b.evictExcessIdleKeyed(agent.ID, poolKey)
		}
		sess = spawned
	}

	ch := make(chan ChatEvent, 64)
	turnDone := make(chan struct{})
	promptID := "prompt-" + piShortRand()

	sess.mu.Lock()
	if sess.closing || sess.state == sessDead {
		sess.mu.Unlock()
		close(ch)
		return nil, errors.New("pi: persistent session closed before prompt")
	}
	sess.acc = newPiTurnAccumulator(target.provider, target.model)
	sess.turnSink = ch
	sess.turnCtx = ctx
	sess.turnAborted = false
	sess.turnDone = turnDone
	sess.pendingPromptID = promptID
	sess.mu.Unlock()

	if err := sess.stdinW.writeCommand(map[string]any{
		"id":      promptID,
		"type":    "prompt",
		"message": userMessage,
	}); err != nil {
		sess.mu.Lock()
		sess.finishTurnLocked("pi: write prompt failed: "+err.Error(), false)
		sess.mu.Unlock()
		b.evictSession(poolKey, sess)
		sess.closeAsync()
		return nil, fmt.Errorf("pi: write prompt: %w", err)
	}

	if opts.OnSteerReady != nil {
		opts.OnSteerReady(func(text string) error {
			return sess.stdinW.writeCommand(map[string]any{
				"id":      "steer-" + piShortRand(),
				"type":    "steer",
				"message": text,
			})
		})
	}

	// Watch for turn cancellation.
	go func() {
		select {
		case <-turnDone:
			return
		case <-ctx.Done():
			sess.mu.Lock()
			sess.turnAborted = true
			sess.mu.Unlock()
			_ = sess.stdinW.writeCommand(map[string]any{"id": "abort-" + piShortRand(), "type": "abort"})
			select {
			case <-turnDone:
			case <-time.After(piCloseGrace):
				b.evictSession(poolKey, sess)
				sess.forceKill()
			}
		}
	}()

	return ch, nil
}

// CloseSession terminates any live persistent Pi processes (main and keyed)
// for agentID.
func (b *PiBackend) CloseSession(agentID string) {
	b.sessMu.Lock()
	var list []*piPersistentSession
	for pk, s := range b.sessions {
		if s.agentID == agentID {
			list = append(list, s)
			delete(b.sessions, pk)
		}
	}
	b.sessMu.Unlock()
	for _, s := range list {
		s.closeAsync()
	}
}

// CloseSessionSync terminates agentID's persistent Pi processes (main and
// keyed) and waits for them to exit.
func (b *PiBackend) CloseSessionSync(agentID string) {
	b.sessMu.Lock()
	var list []*piPersistentSession
	for pk, s := range b.sessions {
		if s.agentID == agentID {
			list = append(list, s)
			delete(b.sessions, pk)
		}
	}
	b.sessMu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func(sess *piPersistentSession) {
			defer wg.Done()
			sess.closeSync()
		}(s)
	}
	wg.Wait()
}

// CloseKeyedSessionSync terminates the keyed persistent Pi process for
// (agentID, sessionKey), if any, and waits for it to exit.
func (b *PiBackend) CloseKeyedSessionSync(agentID, sessionKey string) {
	if sessionKey == "" {
		return
	}
	pk := keyedPoolKey(agentID, sessionKey)
	b.sessMu.Lock()
	sess := b.sessions[pk]
	delete(b.sessions, pk)
	b.sessMu.Unlock()
	if sess != nil {
		sess.closeSync()
	}
}

// HasKeyedSession reports whether a keyed persistent Pi process is pooled for
// (agentID, sessionKey).
func (b *PiBackend) HasKeyedSession(agentID, sessionKey string) bool {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	return b.sessions[keyedPoolKey(agentID, sessionKey)] != nil
}

// setKeyedIdleTimeout updates the agent's thread idle timeout and reschedules
// (or closes) any idle keyed Pi sessions.
func (b *PiBackend) setKeyedIdleTimeout(a *Agent) {
	if !b.threadIdle.record(a, true) {
		return
	}
	newTimeout := b.threadIdle.get(a.ID)
	b.sessMu.Lock()
	var toClose []*piPersistentSession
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
			if s.reapTimer != nil {
				s.reapTimer.Stop()
				s.reapTimer = nil
			}
			s.mu.Unlock()
			delete(b.sessions, pk)
			toClose = append(toClose, s)
			continue
		}
		s.resetReapTimerWithLocked(rem)
		s.mu.Unlock()
	}
	b.sessMu.Unlock()
	for _, s := range toClose {
		s.closeAsync()
	}
}

// evictExcessIdleKeyed closes the oldest idle keyed Pi sessions for agentID
// when their count exceeds maxIdleKeyedSessionsPerAgent.
func (b *PiBackend) evictExcessIdleKeyed(agentID, keepPoolKey string) {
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
		s    *piPersistentSession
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
	var toClose []*piPersistentSession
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
		s.closeAsync()
	}
}

// CloseAllSessions terminates every live persistent Pi process.
func (b *PiBackend) CloseAllSessions() {
	b.sessMu.Lock()
	list := make([]*piPersistentSession, 0, len(b.sessions))
	for id, s := range b.sessions {
		list = append(list, s)
		delete(b.sessions, id)
	}
	b.sessMu.Unlock()
	for _, s := range list {
		s.closeAsync()
	}
}

// CloseAllSessionsSync terminates every live persistent Pi process and waits
// for them to exit.
func (b *PiBackend) CloseAllSessionsSync() {
	b.sessMu.Lock()
	list := make([]*piPersistentSession, 0, len(b.sessions))
	for id, s := range b.sessions {
		list = append(list, s)
		delete(b.sessions, id)
	}
	b.sessMu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func(sess *piPersistentSession) {
			defer wg.Done()
			sess.closeSync()
		}(s)
	}
	wg.Wait()
}

// Manager helpers mirroring ClaudeBackend / AgyBackend lifecycle hooks.

func (m *Manager) closePiSession(agentID string) {
	if pb, ok := m.backends[ToolPi].(*PiBackend); ok {
		pb.CloseSession(agentID)
	}
}

func (m *Manager) closePiSessionSync(agentID string) {
	if pb, ok := m.backends[ToolPi].(*PiBackend); ok {
		pb.CloseSessionSync(agentID)
	}
}

func (m *Manager) closeAllPiSessions() {
	if pb, ok := m.backends[ToolPi].(*PiBackend); ok {
		pb.CloseAllSessions()
	}
}

func (m *Manager) closeAllPiSessionsSync() {
	if pb, ok := m.backends[ToolPi].(*PiBackend); ok {
		pb.CloseAllSessionsSync()
	}
}

// ClosePiSession terminates the agent's persistent Pi process, if any.
func (m *Manager) ClosePiSession(agentID string) { m.closePiSession(agentID) }

// ClosePiSessionSync terminates the agent's persistent Pi process and waits for it.
func (m *Manager) ClosePiSessionSync(agentID string) { m.closePiSessionSync(agentID) }

// CloseAllPiSessions terminates all persistent Pi processes.
func (m *Manager) CloseAllPiSessions() { m.closeAllPiSessions() }

// CloseAllPiSessionsSync terminates all persistent Pi processes and waits for them.
func (m *Manager) CloseAllPiSessionsSync() { m.closeAllPiSessionsSync() }
