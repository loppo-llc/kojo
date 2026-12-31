package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/proctree"
)

// AgyBackend implements ChatBackend for the "gemini-agy" tool: the
// Antigravity CLI (`agy`), Google's successor to gemini-cli. It drives agy
// headlessly with --input-format/--output-format stream-json: each user
// message goes in as one NDJSON "user" event on stdin (no ARG_MAX limit,
// no flag injection through a leading "-").
//
// Main-chat turns (non-OneShot, empty SessionKey) reuse a persistent live
// agy process across turns by default (see agy_persistent.go), keeping
// stdin open and refreshing .agents/rules/kojo-system-*.md before each
// turn. OneShot and keyed thread turns use the per-turn spawn path, where
// stdin is closed immediately and agy exits after its "result" event.
//
// agy signs in with the operator's Google account (cached credentials in
// the macOS Keychain / ~/.gemini), like claude or grok use the operator's
// own login. kojo does not isolate its home.
//
// Session continuity: the conversation id of the first turn (init /
// result events) is stored per ChatOptions.SessionKey under
// <agentDir>/.agy/ and replayed with --conversation <id> whenever a new
// process is spawned. --continue is never used: it picks the most recent
// conversation for the cwd, which would let a Slack thread take over the
// agent's own conversation.
type AgyBackend struct {
	logger *slog.Logger

	// ephemeral disables the persistent-session pool (used by tests that
	// exercise the per-turn spawn path explicitly).
	ephemeral bool

	sessMu           sync.Mutex
	sessions         map[string]*agyPersistentSession
	onBackgroundTurn BackgroundTurnFunc
	threadIdle       keyedIdleStore
}

func NewAgyBackend(logger *slog.Logger) *AgyBackend {
	return &AgyBackend{
		logger:   logger,
		sessions: make(map[string]*agyPersistentSession),
	}
}

// SetBackgroundTurnHandler registers the Manager callback used to surface
// unsolicited turns arriving on a persistent agy process while idle.
func (b *AgyBackend) SetBackgroundTurnHandler(fn BackgroundTurnFunc) {
	b.sessMu.Lock()
	b.onBackgroundTurn = fn
	b.sessMu.Unlock()
}

func (b *AgyBackend) Name() string { return ToolGeminiAgy }

func (b *AgyBackend) Available() bool { return agyPath() != "" }

// agyPath resolves the agy binary. The official installer puts it in
// ~/.local/bin, which a service-launched kojo may not have on PATH.
func agyPath() string {
	if p, err := exec.LookPath("agy"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "bin", "agy")
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// agyEffortModels lists the models agy takes --effort (low/medium/high)
// for: the bare ids of the families `agy models` lists per effort level
// (agy 1.6.0, paid tier). "" is agy's default model (gemini-4-argon on the
// paid tier, gemini-3.8-flash on the free one; both take the ladder).
// Suffixed ids (gemini-4-argon-high, gpt-oss-120b-medium) conflict with
// --effort. Keep in sync with web toolModels.ts.
var agyEffortModels = map[string]bool{
	"":                  true,
	"gemini-helium":     true,
	"gemini-4-neon":     true,
	"gemini-4-hydrogen": true,
	"gemini-4-carbon":   true,
	"gemini-4-argon":    true,
	"gemini-3.8-flash":  true,
	"claude-opus-5-5":   true,
	"claude-sonnet-5-5": true,
}

// agyXhighModels are the agyEffortModels whose family `agy models` also
// lists at xhigh (gemini-helium-xhigh, gemini-4-neon-xhigh,
// gemini-4-hydrogen-xhigh; agy 1.6.0). Keep in sync with web toolModels.ts.
var agyXhighModels = map[string]bool{
	"gemini-helium":     true,
	"gemini-4-neon":     true,
	"gemini-4-hydrogen": true,
}

// agyConversationIDPattern matches agy conversation ids (UUIDs). Every
// value read from the agent-writable ref files is checked before it
// reaches argv.
var agyConversationIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// agyEnvStrip lists the inherited variables a turn must not see.
var agyEnvStrip = []string{"AGENT_BROWSER_SESSION", "AGENT_BROWSER_COOKIE_DIR", "ANTIGRAVITY_CONVERSATION_ID"}

// agyPrintTimeout disables agy's own print-mode deadline; kojo's turn
// timeout bounds the run.
const agyPrintTimeout = "0s"

// agyExitGrace bounds how long agy may keep running after it printed the
// turn's result event. With stdin closed it should exit on its own; one
// that does not (e.g. waiting on a background task) is terminated so the
// turn does not hang.
var agyExitGrace = 30 * time.Second

// buildAgyArgs renders the argv of one run; agentName is the custom agent
// to select, or "" for none.
func buildAgyArgs(resumeID string, agent *Agent, agentName string) []string {
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--print-timeout", agyPrintTimeout,
		// Headless mode: tools needing approval would be soft-denied.
		"--dangerously-skip-permissions",
		// A message starting with "/" is text for the model, not a CLI
		// command (which would end a stream-json session with an error).
		"--disable-slash-commands",
	}
	if resumeID != "" {
		args = append(args, "--conversation", resumeID)
	}
	if agentName != "" {
		args = append(args, "--agent", agentName)
	}
	if agent.Model != "" {
		args = append(args, "--model", agent.Model)
	}
	// A stored effort the model has no ladder for would fail the run
	// ("--effort is not supported for model ...").
	if agent.Effort != "" && ValidToolModelEffort(ToolGeminiAgy, agent.Model, agent.Effort) {
		args = append(args, "--effort", agent.Effort)
	}
	return args
}

// agyUserMessageLine renders the stdin event carrying the prompt.
func agyUserMessageLine(text string) ([]byte, error) {
	b, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": map[string]any{"content": text},
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func (b *AgyBackend) Chat(ctx context.Context, agent *Agent, userMessage string, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
	// Persistent-session fast path: main chat (empty SessionKey) and keyed
	// thread turns (when ThreadIdleTimeout > 0) reuse a live agy process across
	// turns. OneShot and disabled-idle keyed turns use the per-turn path below.
	if persistentSessionsEnabled() && !b.ephemeral && !opts.OneShot && (opts.SessionKey == "" || agent.ThreadIdleTimeout() > 0) {
		return b.chatViaSession(ctx, agent, userMessage, systemPrompt, opts)
	}
	return b.chatPerTurn(ctx, agent, userMessage, systemPrompt, opts)
}

func (b *AgyBackend) chatPerTurn(ctx context.Context, agent *Agent, userMessage string, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
	bin := agyPath()
	if bin == "" {
		return nil, fmt.Errorf("agy (Antigravity CLI) not found in PATH")
	}
	dir := agentDir(agent.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create agent dir: %w", err)
	}

	persistKey := opts.SessionKey
	var resumeID string
	if !opts.OneShot {
		resumeID = readAgyConversationID(dir, persistKey)
		if resumeID != "" && !agyConversationExists(resumeID) {
			b.logger.Info("agy: stored conversation is gone, starting fresh",
				"agent", agent.ID, "staleId", resumeID)
			_ = os.Remove(agyConversationRefPath(dir, persistKey))
			resumeID = ""
		}
		if resumeID != "" && agyConversationResetDue(resumeID, persistKey, opts.AutomatedTrigger, agent.ID, agent.ResumeIdleDuration(), b.logger) &&
			dropAgyConversation(dir, persistKey, resumeID, b.logger) {
			resumeID = ""
		}
	}

	userMessage = injectSessionContexts(userMessage, opts, resumeID != "")
	// A fresh conversation has no history of its own: bootstrap it with the
	// bounded transcript excerpt, as the grok / claude backends do.
	if !opts.OneShot && resumeID == "" && opts.FreshSessionContext == "" && opts.RecentMessagesContext != "" {
		userMessage = injectRecentMessagesContext(userMessage, opts.RecentMessagesContext)
	}
	sharedPrompt, extra := splitAgySystemPrompt(systemPrompt, opts.SystemPromptExtraApplied)
	if resumeID != "" && agyResumeExtraChanged(readAgyConversationExtra(dir, resumeID), extra) {
		userMessage = agyResumeExtraNotice(extra) + userMessage
	}
	input, err := agyUserMessageLine(userMessage)
	if err != nil {
		return nil, fmt.Errorf("encode prompt: %w", err)
	}

	mcpConfig, err := renderAgyMCPConfig(opts.MCPServers)
	if err != nil {
		return nil, fmt.Errorf("render agy MCP config: %w", err)
	}
	// Release any persistent main-chat session holding a different mcp_config.json
	// so this per-turn call does not block until the 30-minute idle reap.
	b.evictConflictingSession(agent.ID, mcpConfig)
	// The shared prompt goes to the always_on rules, which agy reads again
	// for a resumed conversation; every turn of the agent shares them. The
	// per-call extra (thread / Slack context) goes to a custom agent named
	// after its body, so a thread turn never waits for a main-chat agy to
	// exit because of it. agy freezes that body with the conversation; a
	// changed extra reaches a resumed one through agyResumeExtraNotice.
	managed := map[string]string{agyMCPConfigPath(dir): mcpConfig}
	for name, body := range renderAgyRules(sharedPrompt) {
		managed[filepath.Join(agyRulesDir(dir), name)] = body
	}
	var agentName string
	var ephemeral []string
	if sharedPrompt != "" || extra != "" {
		body := agyAgentDefBody(extra)
		agentName = agyAgentName(body)
		defPath := agyAgentDefPath(dir, agentName)
		managed[defPath] = renderAgyAgentDef(agentName, body)
		ephemeral = append(ephemeral, defPath)
	}
	release, err := holdAgyWorkspace(ctx, dir, opts.PromptGeneration, managed, ephemeral...)
	if err != nil {
		return nil, fmt.Errorf("prepare agy workspace: %w", err)
	}

	cmd := exec.CommandContext(ctx, bin, buildAgyArgs(resumeID, agent, agentName)...)
	cmd.Env = appendKojoTurnEnv(filterEnv(agyEnvStrip, agent.ID, dir), opts)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(input)
	// agy runs run_command children in their own session (a pty), so
	// neither a SIGTERM to agy nor one to its process group reaches them:
	// a cancelled `sleep 60` would outlive the turn. Kill the whole
	// descendant tree instead, identified at start so a reused pid is
	// never signalled.
	// The ctx watcher can fire before Identify runs below, so Cancel
	// waits for the identity first. Without a known identity the tree
	// snapshot could run after Wait reaped agy and hit a reused pid, so
	// it falls back to os.Process.Kill, which cannot signal a stranger.
	// The kill runs off the Cancel callback (exec holds Wait on it) and
	// closes agyKilled when done; the cancel path waits for that, as
	// OpenCode's awaitKill does, so no descendant outlives the turn.
	var (
		agyIdentMu sync.Mutex
		killOnce   sync.Once
		agyIdent   proctree.Ident
		agyKilled  chan struct{}
	)
	identReady := make(chan struct{})
	cmd.Cancel = func() error {
		<-identReady
		killOnce.Do(func() {
			agyIdentMu.Lock()
			id := agyIdent
			killed := make(chan struct{})
			agyKilled = killed
			agyIdentMu.Unlock()
			proc := cmd.Process
			go func() {
				defer close(killed)
				if id == (proctree.Ident{}) {
					_ = proc.Kill()
					return
				}
				proctree.KillTreeIdent(proc.Pid, id, 5*time.Second)
			}()
		})
		return nil
	}
	awaitKill := func() {
		agyIdentMu.Lock()
		killed := agyKilled
		agyIdentMu.Unlock()
		if killed != nil {
			<-killed
		}
	}
	cmd.WaitDelay = 10 * time.Second

	var stderrBuf bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderrBuf, limit: 4096}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		release()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		release()
		return nil, fmt.Errorf("start agy: %w", err)
	}

	ident := proctree.Identify(cmd.Process.Pid)
	agyIdentMu.Lock()
	agyIdent = ident
	agyIdentMu.Unlock()
	close(identReady)

	ch := make(chan ChatEvent, 64)
	go func() {
		defer close(ch)
		defer release()

		send := func(e ChatEvent) bool { return ctxSend(ctx, ch, e) }

		var exitTimer *time.Timer
		var timerDone chan struct{}
		onResult := func() {
			timerDone = make(chan struct{})
			exitTimer = time.AfterFunc(agyExitGrace, func() {
				defer close(timerDone)
				b.logger.Warn("agy: still running after its result event, terminating", "agent", agent.ID)
				_ = cmd.Cancel()
			})
		}
		thoughts := newAgyThoughtReader(b.logger)
		result := parseAgyStream(stdout, b.logger, send, onResult, thoughts.Lookup)
		thoughts.Close()
		// The stream is not known to carry every error step; the
		// transcript does. An error logged after the last response is
		// this turn's failure, and so is one the transcript cannot rule
		// out.
		if result.errorSuperseded {
			if found, ok := agyTranscriptHasErrorAfter(agyTranscriptPath(result.conversationID), result.lastResponseDone); found || !ok {
				result.errorSuperseded = false
			}
		}
		waitErr := cmd.Wait()
		killedAfterResult := false
		if exitTimer != nil {
			killedAfterResult = !exitTimer.Stop()
			if killedAfterResult {
				<-timerDone
			}
		}
		awaitKill()
		if result.conversationID != "" {
			if opts.OneShot && !agyConversationIDPersisted(dir, result.conversationID) {
				if _, err := removeAgyConversation(result.conversationID); err != nil {
					b.logger.Warn("agy: OneShot cleanup failed", "agent", agent.ID, "err", err)
					recordAgyConversation(dir, result.conversationID, b.logger)
				}
			} else {
				recordAgyConversation(dir, result.conversationID, b.logger)
			}
		}

		if result.cancelled || ctx.Err() != nil {
			emitCancelDone(ctx, ch, cleanAgyContent(result.text), result.thinking, result.toolUses, result.usage)
			return
		}

		if killedAfterResult && result.gotResult {
			waitErr = nil
		}
		processError := classifyAgyError(result, waitErr, stderrBuf.String())
		if result.errorSuperseded && processError == "" {
			b.logger.Info("agy: ignored error status superseded by a later response",
				"agent", agent.ID, "err", result.errorMessage)
		}
		// A turn that still produced text does not surface denials as an
		// error, but keep them in the log so a partial answer is traceable.
		if len(result.deniedActions) > 0 {
			b.logger.Warn("agy: tool permission denied",
				"agent", agent.ID, "actions", result.deniedActions, "status", result.status)
		}
		if processError != "" {
			b.logger.Warn("agy turn failed", "agent", agent.ID, "err", processError,
				"waitErr", waitErr, "stderr", stderrBuf.String())
		}

		// A stored conversation agy no longer knows fails the turn before
		// any output; drop the ref so the next turn starts fresh instead of
		// failing the same way.
		if resumeID != "" && result.text == "" && processError != "" && isAgyStaleConversationError(processError) {
			_ = os.Remove(agyConversationRefPath(dir, persistKey))
			b.logger.Info("agy: dropped stale conversation id after resume failure",
				"agent", agent.ID, "staleId", resumeID)
		}

		if processError != "" && result.text == "" {
			send(ChatEvent{Type: "error", ErrorMessage: processError})
			return
		}

		if !opts.OneShot && result.conversationID != "" {
			if result.conversationID != resumeID {
				writeAgyConversationID(dir, persistKey, result.conversationID, b.logger)
			}
			writeAgyConversationExtra(dir, result.conversationID, extra, b.logger)
		}

		msg := assembleAssistantMessage(cleanAgyContent(result.text), result.thinking, result.toolUses, result.usage)
		send(ChatEvent{Type: "done", Message: msg, Usage: result.usage, ErrorMessage: processError})
	}()
	return ch, nil
}

// splitAgySystemPrompt separates the per-call extra the manager appended
// to systemPrompt (ChatOptions.SystemPromptExtraApplied) from the prompt
// shared by every turn of the agent.
func splitAgySystemPrompt(systemPrompt, applied string) (shared, extra string) {
	if applied == "" || !strings.HasSuffix(systemPrompt, applied) {
		return systemPrompt, ""
	}
	shared = strings.TrimSuffix(systemPrompt, applied)
	return strings.TrimSuffix(shared, "\n\n"), applied
}

// agyResumeExtraChanged reports whether a resumed conversation last given
// the extra recorded as stored (a digest, "" when unrecorded) needs to be
// told about extra. An unrecorded conversation with no extra needs nothing.
func agyResumeExtraChanged(stored, extra string) bool {
	if stored == "" {
		return extra != ""
	}
	return stored != agyExtraDigest(extra)
}

// agyResumeExtraNotice carries a per-call extra to a resumed conversation
// that has not been given it yet: agy keeps the custom agent body the
// conversation was created with, so a Slack thread's poster or a legacy
// conversation (whose extra used to live in the rules) would otherwise
// run on stale or missing instructions. An empty extra withdraws the
// earlier ones.
func agyResumeExtraNotice(extra string) string {
	if extra == "" {
		return "<kojo-conversation-instructions>\n" +
			"Earlier instructions specific to this conversation (including those in your agent definition) no longer apply; keep following the kojo rules.\n" +
			"</kojo-conversation-instructions>\n\n"
	}
	return "<kojo-conversation-instructions>\n" +
		"These instructions for this conversation replace any earlier ones (including those in your agent definition):\n\n" +
		extra + "\n</kojo-conversation-instructions>\n\n"
}

// classifyAgyError turns the outcome of one agy run into the message the
// user sees, or "" for a successful turn.
//
// agy (1.5.11) derives a resumed conversation's result status from its
// whole trajectory: once any turn logged an ERROR_MESSAGE step (e.g. a
// retried 503), every later result of that conversation reports
// status=ERROR with that old error, even though the run finished normally.
// An ERROR whose run ended with a finished agent_response and streamed no
// error_message step after it is therefore not this turn's failure.
func classifyAgyError(res *agyStreamResult, waitErr error, stderr string) string {
	if res.streamError != "" {
		return agyHintAuth(res.streamError, stderr)
	}
	if res.gotResult && res.status != "SUCCESS" && !res.errorSuperseded {
		msg := res.errorMessage
		if msg == "" {
			msg = "agy run ended with status " + res.status
		}
		if len(res.deniedActions) > 0 {
			msg += " (denied tool permission: " + strings.Join(res.deniedActions, ", ") + ")"
		}
		return agyHintAuth(msg, stderr)
	}
	if waitErr != nil {
		msg := "agy: " + waitErr.Error()
		if s := strings.TrimSpace(stderr); s != "" {
			msg += ": " + s
		}
		return agyHintAuth(msg, stderr)
	}
	if !res.gotResult {
		msg := "agy exited without a result"
		if s := strings.TrimSpace(stderr); s != "" {
			msg += ": " + s
		}
		return msg
	}
	if res.text == "" && len(res.deniedActions) > 0 {
		return "agy denied tool permission: " + strings.Join(res.deniedActions, ", ")
	}
	return ""
}

// agyHintAuth points a sign-in failure at its fix: headless agy cannot
// sign in by itself.
func agyHintAuth(msg, stderr string) string {
	lower := strings.ToLower(msg + "\n" + stderr)
	if strings.Contains(lower, "authentication required") || strings.Contains(lower, "authentication failed") {
		return msg + " — sign in by running `agy` once in a terminal on this host"
	}
	return msg
}

func isAgyStaleConversationError(msg string) bool {
	lower := strings.ToLower(msg)
	if !strings.Contains(lower, "conversation") {
		return false
	}
	for _, n := range []string{"not found", "no conversation", "does not exist", "unknown", "invalid"} {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// agyStreamResult collects the stream of one agy run.
type agyStreamResult struct {
	text           string
	thinking       string
	toolUses       []ToolUse
	usage          *Usage
	conversationID string
	status         string
	errorMessage   string
	response       string
	deniedActions  []string
	streamError    string
	gotResult      bool
	cancelled      bool
	// errorSuperseded marks an ERROR result whose error no streamed step
	// of this run left standing: no error_message step came after the
	// run's last finished agent_response (step lastResponseDone). See
	// classifyAgyError.
	errorSuperseded  bool
	lastResponseDone int
	// resultUsage carries the raw usage from the terminal "result" event
	// (conversation-cumulative in agy >= 1.6). usedStepUsage is true when
	// usage was summed from per-step DONE step_update events instead, so
	// callers know usage is already per-turn.
	resultUsage   *Usage
	usedStepUsage bool
}

type agyUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
}

type agyToolInfo struct {
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
	Output     json.RawMessage `json:"output"`
	Error      *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type agyStreamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		ConversationID string       `json:"conversation_id"`
		StepIndex      int          `json:"step_index"`
		State          string       `json:"state"`
		StepType       string       `json:"step_type"`
		ToolName       string       `json:"tool_name"`
		TextDelta      string       `json:"text_delta"`
		ThinkingDelta  string       `json:"thinking_delta"`
		ToolInfo       *agyToolInfo `json:"tool_info"`
		Usage          *agyUsage    `json:"usage"`
	} `json:"step_update"`
	Status string `json:"status"`
	Error  string `json:"error"`
	Result *struct {
		ConversationID string    `json:"conversation_id"`
		Status         string    `json:"status"`
		Response       string    `json:"response"`
		Error          string    `json:"error"`
		Usage          *agyUsage `json:"usage"`
		DeniedActions  []struct {
			Action      string `json:"action"`
			DisplayName string `json:"display_name"`
		} `json:"denied_actions"`
	} `json:"result"`
}

// agyTurnAccumulator accumulates one turn's stream-json events. Shared by
// both the per-turn parseAgyStream path and the persistent agyPersistentSession
// readLoop (which creates a fresh accumulator for each turn).
type agyTurnAccumulator struct {
	logger   *slog.Logger
	send     func(ChatEvent) bool
	onResult func()
	thought  func(convID string, idx int) (string, bool)

	res              *agyStreamResult
	textBuf          strings.Builder
	thinkBuf         strings.Builder
	lastTextStep     int
	lastFatalLine    string
	toolUses         []ToolUse
	toolStarted      map[int]bool
	toolDone         map[int]bool
	thoughtDone      map[int]bool
	thoughtPending   []int // agent_response steps whose thought was not readable by DONE
	lastResponseDone int
	lastErrorStep    int
	stepUsage        Usage
	stepUsageSeen    map[int]bool
	hasStepUsage     bool
	cancelled        bool
}

func newAgyTurnAccumulator(logger *slog.Logger, convID string, send func(ChatEvent) bool, onResult func(), thought func(convID string, idx int) (string, bool)) *agyTurnAccumulator {
	return &agyTurnAccumulator{
		logger:           logger,
		send:             send,
		onResult:         onResult,
		thought:          thought,
		res:              &agyStreamResult{conversationID: convID},
		lastTextStep:     -1,
		toolStarted:      map[int]bool{},
		toolDone:         map[int]bool{},
		thoughtDone:      map[int]bool{},
		lastResponseDone: -1,
		lastErrorStep:    -1,
		stepUsageSeen:    map[int]bool{},
	}
}

func (a *agyTurnAccumulator) emitThought(t string) bool {
	if a.thinkBuf.Len() > 0 {
		t = "\n\n" + t
	}
	a.thinkBuf.WriteString(t)
	return a.send(ChatEvent{Type: "thinking", Delta: t})
}

// feedEvent processes one decoded agy stream-json event. Returns (isResult, ok),
// where ok=false means send rejected an event (cancelled).
func (a *agyTurnAccumulator) feedEvent(ev agyStreamEvent) (isResult bool, ok bool) {
	switch ev.Event {
	case "init":
		if ev.ConversationID != "" {
			a.res.conversationID = ev.ConversationID
		}
	case "step_update":
		su := ev.StepUpdate
		if su == nil {
			return false, true
		}
		if su.ConversationID != "" && a.res.conversationID == "" {
			a.res.conversationID = su.ConversationID
		}
		if su.State == "DONE" && su.Usage != nil && !a.stepUsageSeen[su.StepIndex] {
			a.stepUsageSeen[su.StepIndex] = true
			a.hasStepUsage = true
			a.stepUsage.InputTokens += su.Usage.InputTokens
			a.stepUsage.OutputTokens += su.Usage.OutputTokens + su.Usage.ThinkingTokens
			a.stepUsage.CacheReadInputTokens += su.Usage.CacheReadTokens
		}
		if su.ThinkingDelta != "" {
			a.thinkBuf.WriteString(su.ThinkingDelta)
			if !a.send(ChatEvent{Type: "thinking", Delta: su.ThinkingDelta}) {
				a.cancelled = true
				return false, false
			}
		}
		switch su.StepType {
		case "error_message":
			a.lastErrorStep = max(a.lastErrorStep, su.StepIndex)
		case "agent_response":
			if su.State == "DONE" {
				a.lastResponseDone = max(a.lastResponseDone, su.StepIndex)
			}
			if a.thought != nil && !a.thoughtDone[su.StepIndex] && su.ThinkingDelta == "" {
				convID := su.ConversationID
				if convID == "" {
					convID = a.res.conversationID
				}
				t, ok := a.thought(convID, su.StepIndex)
				if (ok && t != "") || su.State == "DONE" {
					a.thoughtDone[su.StepIndex] = true
					if !ok && su.State == "DONE" {
						a.thoughtPending = append(a.thoughtPending, su.StepIndex)
					}
				}
				if t != "" && !a.emitThought(t) {
					a.cancelled = true
					return false, false
				}
			}
			if su.TextDelta != "" {
				delta := su.TextDelta
				if a.lastTextStep != su.StepIndex && a.textBuf.Len() > 0 {
					current := a.textBuf.String()
					if !strings.HasSuffix(current, "\n\n") {
						if strings.HasSuffix(current, "\n") {
							delta = "\n" + delta
						} else {
							delta = "\n\n" + delta
						}
					}
				}
				a.lastTextStep = su.StepIndex
				a.textBuf.WriteString(delta)
				if !a.send(ChatEvent{Type: "text", Delta: delta}) {
					a.cancelled = true
					return false, false
				}
			}
		case "tool":
			id := "agy-step-" + strconv.Itoa(su.StepIndex)
			name := su.ToolName
			var input string
			if su.ToolInfo != nil {
				if name == "" {
					name = su.ToolInfo.Name
				}
				input = agyRawJSON(su.ToolInfo.Parameters)
			}
			if !a.toolStarted[su.StepIndex] {
				a.toolStarted[su.StepIndex] = true
				a.toolUses = append(a.toolUses, ToolUse{ID: id, Name: name, Input: input})
				if !a.send(ChatEvent{Type: "tool_use", ToolUseID: id, ToolName: name, ToolInput: input}) {
					a.cancelled = true
					return false, false
				}
			} else if input != "" {
				for i := range a.toolUses {
					if a.toolUses[i].ID == id && a.toolUses[i].Input == "" {
						a.toolUses[i].Input = input
					}
				}
			}
			if (su.State == "DONE" || su.State == "ERROR") && !a.toolDone[su.StepIndex] {
				a.toolDone[su.StepIndex] = true
				output := ""
				if su.ToolInfo != nil {
					output = agyToolOutput(su.ToolInfo)
				}
				if output == "" && su.State == "ERROR" {
					output = "Error"
				}
				matchToolOutput(a.toolUses, id, name, output)
				if !a.send(ChatEvent{Type: "tool_result", ToolUseID: id, ToolName: name, ToolOutput: output}) {
					a.cancelled = true
					return false, false
				}
			}
		}
	case "":
		// Some early fatal errors are emitted as bare result objects.
		if ev.Status != "" {
			a.res.gotResult = true
			a.res.status = ev.Status
			a.res.errorMessage = ev.Error
			if a.onResult != nil {
				a.onResult()
				a.onResult = nil
			}
			return true, true
		}
	case "result":
		r := ev.Result
		if r == nil {
			return false, true
		}
		a.res.gotResult = true
		if r.ConversationID != "" {
			a.res.conversationID = r.ConversationID
		}
		// Last chance for thoughts that were not readable when their
		// step finished (store write lagging the stream).
		if a.thought != nil {
			for _, idx := range a.thoughtPending {
				if t, _ := a.thought(a.res.conversationID, idx); t != "" && !a.emitThought(t) {
					a.cancelled = true
					return true, false
				}
			}
		}
		a.thoughtPending = nil
		a.res.status = r.Status
		a.res.errorMessage = r.Error
		for _, action := range r.DeniedActions {
			name := action.DisplayName
			if name == "" {
				name = action.Action
			}
			a.res.deniedActions = append(a.res.deniedActions, name)
		}
		a.res.response = r.Response
		if r.ConversationID != "" {
			a.res.conversationID = r.ConversationID
		}
		if r.Usage != nil {
			a.res.resultUsage = &Usage{
				InputTokens:          r.Usage.InputTokens,
				OutputTokens:         r.Usage.OutputTokens + r.Usage.ThinkingTokens,
				CacheReadInputTokens: r.Usage.CacheReadTokens,
			}
		}
		if a.hasStepUsage {
			u := a.stepUsage
			a.res.usage = &u
			a.res.usedStepUsage = true
		} else if a.res.resultUsage != nil {
			u := *a.res.resultUsage
			a.res.usage = &u
		}
		if a.onResult != nil {
			a.onResult()
			a.onResult = nil
		}
		return true, true
	}
	return false, true
}

// feedRawLine parses one trimmed non-empty line and feeds it into the accumulator.
func (a *agyTurnAccumulator) feedRawLine(line []byte) (isResult bool, ok bool) {
	if len(line) == 0 {
		return false, true
	}
	if line[0] != '{' {
		text := string(line)
		if strings.HasPrefix(text, "error:") || strings.HasPrefix(text, "AGY_ERROR:") {
			a.lastFatalLine = text
		}
		return false, true
	}
	var ev agyStreamEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		a.logger.Debug("agy parse line", "err", err, "line", string(line))
		return false, true
	}
	return a.feedEvent(ev)
}

func (a *agyTurnAccumulator) finalize(cancelled bool) *agyStreamResult {
	res := a.res
	res.text = a.textBuf.String()
	res.thinking = a.thinkBuf.String()
	res.toolUses = a.toolUses
	if !res.gotResult && res.streamError == "" {
		res.streamError = a.lastFatalLine
	}
	res.cancelled = cancelled || a.cancelled
	res.lastResponseDone = a.lastResponseDone
	res.errorSuperseded = res.gotResult && res.status == "ERROR" &&
		a.lastResponseDone >= 0 && a.lastErrorStep < a.lastResponseDone
	if !res.cancelled && res.text == "" && res.response != "" {
		res.text = res.response
	}
	if res.usage == nil && a.hasStepUsage {
		u := a.stepUsage
		res.usage = &u
		res.usedStepUsage = true
	}
	return res
}

// parseAgyStream reads agy --output-format stream-json events:
//
//	{"event":"init","conversation_id":"...","init":{...}}
//	{"event":"step_update","step_update":{"step_index":n,"state":"ACTIVE|DONE",
//	    "step_type":"agent_response|tool|user_input|...","text_delta":"...",
//	    "tool_name":"...","tool_info":{"name","parameters","output","error"}}}
//	{"event":"result","result":{"status","response","error","usage",...}}
//
// text_delta fragments are incremental on both ACTIVE and DONE events.
// Unknown events and step types are skipped. onResult is called once, when
// the result event arrives. A send that returns false (context cancelled)
// stops parsing and marks the result cancelled.
//
// thought, when non-nil, fetches the thought summary of an agent_response
// step that stream-json withholds; ok=false means "not stored yet", so it
// is retried on that step's later events (until DONE).
func parseAgyStream(r io.Reader, logger *slog.Logger, send func(ChatEvent) bool, onResult func(), thought func(convID string, idx int) (string, bool)) *agyStreamResult {
	acc := newAgyTurnAccumulator(logger, "", send, onResult, thought)
	scanner := newSkippingLineScanner(r)
	loggedSkips := 0
	for scanner.Scan() {
		if n := scanner.Skipped(); n > loggedSkips {
			logger.Warn("agy stream: dropped oversized JSONL line(s)", "dropped", n-loggedSkips)
			loggedSkips = n
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		_, ok := acc.feedRawLine(line)
		if !ok {
			return acc.finalize(true)
		}
	}
	return acc.finalize(false)
}

// agyRawJSON renders a JSON value for display: strings unquoted, null as "".
func agyRawJSON(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func agyToolOutput(ti *agyToolInfo) string {
	out := agyRawJSON(ti.Output)
	if ti.Error != nil && ti.Error.Message != "" {
		if out != "" {
			return out + "\n" + ti.Error.Message
		}
		return ti.Error.Message
	}
	return out
}

// file:// links are IDE-local; preserve the label for Slack and the WebUI.
var agyFileLinkPattern = regexp.MustCompile(`\[([^\]\n]+)\]\(file://[^)\s]*\)`)

func cleanAgyContent(s string) string { return agyFileLinkPattern.ReplaceAllString(s, "$1") }
