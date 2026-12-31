package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/tts"
)

// ValidateTTS checks a TTSConfig against the canonical model/voice
// allow-lists. Empty Model/Voice are accepted (treated as "use default"
// at synthesize time). A retired Gemini model is rewritten to its
// replacement so a client resubmitting an old config can still save.
// StylePrompt is length-clipped, not validated.
func ValidateTTS(c *TTSConfig) error {
	if c == nil {
		return nil
	}
	switch c.Provider {
	case "", tts.ProviderGemini:
		c.Model = tts.MigrateModel(c.Model)
		if c.Model != "" && !tts.IsValidModel(c.Model) {
			return fmt.Errorf("invalid tts model: %q", c.Model)
		}
		if c.Voice != "" && !tts.IsValidVoice(c.Voice) {
			return fmt.Errorf("invalid tts voice: %q", c.Voice)
		}
	case tts.ProviderGrok:
		// Grok ignores Model; voice is an xAI voice_id (built-in or custom).
		if c.Voice != "" && !tts.IsValidGrokVoice(c.Voice) {
			return fmt.Errorf("invalid grok tts voice: %q", c.Voice)
		}
	default:
		return fmt.Errorf("invalid tts provider: %q", c.Provider)
	}
	if l := len([]rune(c.StylePrompt)); l > 500 {
		return fmt.Errorf("tts stylePrompt too long: %d runes (max 500)", l)
	}
	return nil
}

// SlackBotConfig is the configuration of the Slack bot that used to be
// built into kojo. Slack is now the "slack" extension package and
// nothing acts on this type; it remains so the settings an older kojo
// stored can be read and handed to the package (see legacy_slack.go).
type SlackBotConfig struct {
	Enabled       bool `json:"enabled"`
	ThreadReplies bool `json:"threadReplies"` // always reply in-thread (default true)

	// Reaction patterns — which message types the bot responds to.
	// All default to true for backwards compatibility.
	RespondDM      *bool `json:"respondDM,omitempty"`      // respond to direct messages
	RespondMention *bool `json:"respondMention,omitempty"` // respond to @mentions in channels
	RespondThread  *bool `json:"respondThread,omitempty"`  // auto-reply in threads with history
}

// ReactDM returns whether the bot should respond to direct messages.
func (c *SlackBotConfig) ReactDM() bool { return c.RespondDM == nil || *c.RespondDM }

// ReactMention returns whether the bot should respond to @mentions.
func (c *SlackBotConfig) ReactMention() bool { return c.RespondMention == nil || *c.RespondMention }

// ReactThread returns whether the bot should auto-reply in threads with history.
func (c *SlackBotConfig) ReactThread() bool { return c.RespondThread == nil || *c.RespondThread }

// TTSConfig holds per-agent text-to-speech configuration.
//
// Validation lives in (*Manager).Update — the model and voice are checked
// against fixed allow-lists from internal/tts before being stored, so a
// hand-edited agents.json with garbage values can't reach the synthesize
// path.
type TTSConfig struct {
	// Enabled gates the chat UI's TTS controls for this agent: a disabled
	// agent is never auto-played. An explicit synthesize request from the
	// agent itself or the Owner still works.
	Enabled bool `json:"enabled"`
	// Provider selects the synthesis backend: "gemini" (default when empty)
	// or "grok" (xAI). Grok ignores Model/StylePrompt.
	Provider string `json:"provider,omitempty"`
	// Model is the Gemini TTS model id (e.g. "gemini-3.8-flash-lite-tts").
	// Empty = use the kojo default. Unused when Provider is "grok".
	Model string `json:"model,omitempty"`
	// Voice picks the voice. For gemini it is a catalog voice, an Extended
	// Voice Library id, or a saved/one-shot custom voice ("voice_...",
	// "voicekey_..."); for grok it is an xAI voice_id. Empty = provider default.
	Voice string `json:"voice,omitempty"`
	// StylePrompt is a free-form natural-language delivery instruction
	// ("落ち着いた日本語で淡々と…") sent as a speech_metadata annotation.
	// Empty = no style, the voice's own delivery. Gemini only — grok has
	// no free-text style field and ignores this.
	StylePrompt string `json:"stylePrompt,omitempty"`
}

// ValidSilentHours validates the silent hours range.
// Both must be empty (no restriction) or both must be valid HH:MM format.
func ValidSilentHours(start, end string) error {
	if start == "" && end == "" {
		return nil
	}
	if (start == "") != (end == "") {
		return fmt.Errorf("both silentStart and silentEnd must be set, or both empty")
	}
	if _, err := time.Parse("15:04", start); err != nil {
		return fmt.Errorf("invalid silentStart: %s", start)
	}
	if _, err := time.Parse("15:04", end); err != nil {
		return fmt.Errorf("invalid silentEnd: %s", end)
	}
	if start == end {
		return fmt.Errorf("silentStart and silentEnd must differ")
	}
	return nil
}

// IsInSilentHours checks if the current local time is within the silent window.
// Returns false if no restriction is set (both empty = never silent).
// Supports overnight ranges (e.g., 23:00-09:00).
func IsInSilentHours(start, end string) bool {
	if start == "" || end == "" {
		return false
	}
	now := time.Now()
	nowMinutes := now.Hour()*60 + now.Minute()

	s, _ := time.Parse("15:04", start)
	e, _ := time.Parse("15:04", end)
	startMin := s.Hour()*60 + s.Minute()
	endMin := e.Hour()*60 + e.Minute()

	if startMin <= endMin {
		// Normal range: e.g., 01:00-07:00
		return nowMinutes >= startMin && nowMinutes < endMin
	}
	// Overnight range: e.g., 23:00-09:00
	return nowMinutes >= startMin || nowMinutes < endMin
}

// allowedEfforts defines valid effort levels. Empty string is allowed (= default).
var allowedEfforts = map[string]bool{
	"": true, "none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// ValidEffort returns true if the given effort level is valid.
func ValidEffort(effort string) bool {
	return allowedEfforts[effort]
}

var allowedThinkingModes = map[string]bool{
	"": true, "on": true, "off": true, "auto": true,
}

// ValidThinkingMode returns true if the given thinking mode is valid.
func ValidThinkingMode(mode string) bool {
	return allowedThinkingModes[mode]
}

// NormalizeThinkingMode normalizes "auto" to "" for storage.
func NormalizeThinkingMode(mode string) string {
	if mode == "auto" {
		return ""
	}
	return mode
}

// xhighModels lists models that support the "xhigh" effort level.
// Anthropic: https://platform.claude.com/docs/en/build-with-claude/effort
// (fetched 2026-12-22) states Claude 4.7 and later models all support the
// full five-level ladder (low..max): Fable 5.2 / 5.1 / 5, Opus 5.6 / 5.5 /
// 5 / 4.8 / 4.7, Sonnet 5.6 / 5.5 / 5, and Haiku 5.5. In Claude Code
// 2.1.354 on the Anthropic API, "opus" resolves to claude-opus-5-6,
// "sonnet" to claude-sonnet-5-6, "fable" to claude-fable-5-2, and "haiku"
// to claude-haiku-5-5.
var xhighModels = map[string]bool{
	"opus": true, "sonnet": true, "fable": true, "haiku": true, "claude-haiku-5-5": true, "claude-sonnet-5-6": true, "claude-sonnet-5-5": true, "claude-sonnet-5": true, "claude-opus-5-6": true, "claude-opus-5-5": true, "claude-opus-5": true, "claude-fable-5-2": true, "claude-fable-5-1": true, "claude-fable-5": true, "claude-opus-4-8": true, "claude-opus-4-7": true,
	// grok CLI 1.0.40's models_cache.json advertises xhigh for grok-4.7,
	// grok-4.7-build-fast and grok-4.6 but only low/medium/high for
	// grok-4.5; none offers max. Keep this in sync with
	// web/src/lib/toolModels.ts xhighModels / grokXhighModels.
	"grok-4.7": true, "grok-4.7-build-fast": true, "grok-4.6": true,
	"gpt-6.3-astra": true, "gpt-6.2-sol": true, "gpt-6.2-astra": true,
	"gpt-6.1-sol": true, "gpt-6.1-terra": true, "gpt-6-sol": true, "gpt-6-astra": true, "gpt-6-luna": true,
	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
	"gpt-5.5": true, "gpt-5.4": true, "gpt-5.4-mini": true,
	"gpt-5.3-codex": true, "gpt-5.2": true,
}

var codexEffortModels = map[string]bool{
	"gpt-6.3-astra": true, "gpt-6.2-sol": true, "gpt-6.2-astra": true,
	"gpt-6.1-sol": true, "gpt-6.1-terra": true, "gpt-6-sol": true, "gpt-6-astra": true, "gpt-6-luna": true,
	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
	"gpt-5.5": true, "gpt-5.4": true, "gpt-5.4-mini": true,
	"gpt-5.3-codex": true, "gpt-5.2": true,
}

// codexMaxEffortModels lists codex models that support the "max" effort
// level. codex CLI 0.177.3 models_cache.json advertises
// low/medium/high/xhigh/max for gpt-6.3-astra, the gpt-6.2 family (sol, astra),
// the gpt-6.1 family (sol, terra), the gpt-6 family (sol, astra, luna) and the
// gpt-5.6 family (sol, terra, luna). Within those, every model except
// gpt-6-luna and gpt-5.6-luna also lists "ultra", and gpt-6.3-astra also lists
// "persistent"; kojo's per-agent effort scale doesn't model either (both are
// session-only in NewSession). Older gpt-5.x models stop at xhigh. Keep in sync
// with web/src/lib/toolModels.ts codexMaxModels.
var codexMaxEffortModels = map[string]bool{
	"gpt-6.3-astra": true, "gpt-6.2-sol": true, "gpt-6.2-astra": true,
	"gpt-6.1-sol": true, "gpt-6.1-terra": true, "gpt-6-sol": true, "gpt-6-astra": true, "gpt-6-luna": true,
	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
}

// grokEffortModels lists the grok CLI's models (1.0.40: grok-4.7,
// grok-4.7-build-fast and grok-4.6 list efforts [xhigh,high,medium,low],
// grok-4.5 lists [high,medium,low]). None advertises max, so max is
// rejected here even though it'd otherwise pass the generic non-codex
// allowance; xhigh is gated per model via xhighModels.
var grokEffortModels = map[string]bool{
	"grok-4.7": true, "grok-4.7-build-fast": true, "grok-4.6": true, "grok-4.5": true,
}

// retiredGrokModels maps model ids the grok CLI no longer accepts onto the
// current default. The rewrite happens both on persisted reads and on create /
// update writes. Every retired id points at the newest model rather than its
// nearest surviving sibling: the standard (non-fast) grok models all bill the
// same input/output rates (only the cached-input rate differs, and 4.7 bills
// exactly like 4.6), so the newest standard id is the choice least likely to
// strand an agent on a model that retires next. grok-4.7-build-fast is
// deliberately not a migration target: it costs twice as much.
var retiredGrokModels = map[string]string{
	"grok-build":             "grok-4.7",
	"grok-composer-2.5-fast": "grok-4.7",
}

// normalizeRetiredGrokModel rewrites model ids retired by the Grok CLI.
// The tool gate is essential: custom-compatible endpoints may legitimately
// expose a model with the same id, and kojo must not reinterpret those names.
func normalizeRetiredGrokModel(tool, model string) string {
	if tool != "grok" {
		return model
	}
	if current, ok := retiredGrokModels[model]; ok {
		return current
	}
	return model
}

// ValidModelEffort returns true if the model+effort combination is valid.
// xhigh is only allowed for specific models.
func ValidModelEffort(model, effort string) bool {
	if !ValidEffort(effort) {
		return false
	}
	if (effort == "none" || effort == "minimal") && !codexEffortModels[model] {
		return false
	}
	if effort == "max" && ((codexEffortModels[model] && !codexMaxEffortModels[model]) || grokEffortModels[model]) {
		return false
	}
	if effort == "xhigh" && !xhighModels[model] {
		return false
	}
	return true
}

// ValidToolModelEffort applies built-in CLI model constraints only to the
// built-in backends. Custom-compatible endpoints own their model namespace;
// a name that happens to match a Grok or Codex model must not inherit kojo's
// assumptions about that built-in model's effort ladder.
func ValidToolModelEffort(tool, model, effort string) bool {
	switch NormalizeToolName(tool) {
	case ToolPi:
		return piValidModelEffort(model, effort)
	case ToolGeminiAgy:
		// agy (1.6.0) takes --effort only for the bare model ids in
		// agyEffortModels, on the ladder `agy models` lists for the
		// family: low/medium/high, plus xhigh for agyXhighModels.
		switch effort {
		case "":
			return true
		case "low", "medium", "high":
			return agyEffortModels[model]
		case "xhigh":
			return agyXhighModels[model]
		}
		return false
	case ToolCustomClaude, ToolCustomCodex, ToolCustomBare:
		// custom-opencode sends no reasoning effort (no variants are
		// defined); the stored value is accepted on the same ladder so a
		// tool switch from another custom-* backend does not 400.
		if !ValidEffort(effort) {
			return false
		}
		// Preserve the pre-tool-aware fallback for an unrecognized model:
		// Claude-style low/medium/high/max are accepted, while Codex-only
		// none/minimal and model-gated xhigh remain rejected. In particular,
		// do not let a coincidental built-in model id alter this ladder.
		return effort != "none" && effort != "minimal" && effort != "xhigh"
	}
	return ValidModelEffort(model, effort)
}

// MaxCronMessageRunes caps the per-agent cron check-in custom message at
// 4096 Unicode code points. The limit is in runes (not bytes) so Japanese
// users can write the same number of characters as ASCII users; the resulting
// byte size can be up to ~16 KiB worst case for 4-byte runes. The message is
// re-injected on every cron run so an unbounded value would inflate every
// prompt and the on-disk agent record.
const MaxCronMessageRunes = 4096

// validateCronMessage trims surrounding whitespace and rejects values that
// exceed MaxCronMessageRunes.
func validateCronMessage(s string) (string, error) {
	trimmed := strings.TrimSpace(s)
	if n := len([]rune(trimmed)); n > MaxCronMessageRunes {
		return "", fmt.Errorf("cronMessage too long: %d runes (max %d)", n, MaxCronMessageRunes)
	}
	return trimmed, nil
}

// maxScheduleMinutes caps free-form minute inputs (timeoutMinutes,
// resumeIdleMinutes) at one week. The UI is a free numeric field, so the
// bound exists only to reject absurd values (typos, hand-edited JSON), not
// to enumerate presets.
const maxScheduleMinutes = 7 * 24 * 60

// ValidTimeout reports whether minutes is an acceptable timeoutMinutes
// value: -1 = no timeout (unbounded check-in context), 0 = "use default"
// (10 minutes at runtime, backward compat), or any positive minute count
// up to one week.
func ValidTimeout(minutes int) bool {
	return minutes == -1 || (minutes >= 0 && minutes <= maxScheduleMinutes)
}

// ValidResumeIdle reports whether minutes is an acceptable
// resumeIdleMinutes value: 0 = "use default" (30 minutes at runtime), or
// any positive minute count up to one week. Per-agent override lets
// high-frequency cron agents reset more aggressively, and lets long-form
// interactive agents extend the protection window before kojo abandons
// --resume on an over-token-threshold session.
func ValidResumeIdle(minutes int) bool {
	return minutes >= 0 && minutes <= maxScheduleMinutes
}

// maxBackgroundMaxMinutes caps backgroundMaxMinutes at one day. The value
// bounds how long a thread's CLI process (and its linger slot) may stay up
// waiting for run_in_background tasks, so it is a resource guard rather than
// a free schedule knob.
const maxBackgroundMaxMinutes = 24 * 60

// ValidBackgroundMax reports whether minutes is an acceptable
// backgroundMaxMinutes value: 0 = "use default" (2 hours at runtime), or any
// positive minute count up to one day.
func ValidBackgroundMax(minutes int) bool {
	return minutes >= 0 && minutes <= maxBackgroundMaxMinutes
}

// maxThreadIdleMinutes caps threadIdleMinutes at one day (mirrors
// maxBackgroundMaxMinutes).
const maxThreadIdleMinutes = 24 * 60

// defaultThreadIdleTimeout is how long an idle thread/keyed persistent process
// stays alive between turns when Agent.ThreadIdleMinutes is 0 (unset). Var for
// tests.
var defaultThreadIdleTimeout = 10 * time.Minute

// maxIdleKeyedSessionsPerAgent caps how many idle (no pending background tasks)
// keyed thread processes one agent may keep warm simultaneously. Active turns
// and sessions lingering for background tasks are never evicted by this cap.
var maxIdleKeyedSessionsPerAgent = 16

// ValidThreadIdle reports whether minutes is an acceptable threadIdleMinutes
// value: -1 = disabled (close after each turn), 0 = use default (10 min at
// runtime), or 1..maxThreadIdleMinutes minutes.
func ValidThreadIdle(minutes int) bool {
	return minutes == -1 || (minutes >= 0 && minutes <= maxThreadIdleMinutes)
}

// defaultResumeIdleDuration is the fallback window when ResumeIdleMinutes
// is 0 (unset). 30 minutes: generous enough that a typical interactive
// lull doesn't reset an over-token-threshold session (token saving beats
// cache-warmth here — resets replay the whole prompt).
const defaultResumeIdleDuration = 30 * time.Minute

// Agent represents a persistent AI persona (friend).
type Agent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Persona string `json:"persona"`           // persona description (markdown)
	Model   string `json:"model"`             // e.g. "sonnet", "opus"
	Effort  string `json:"effort,omitempty"`  // claude/grok/codex effort level
	Tool    string `json:"tool"`              // backend id, see tool_names.go
	WorkDir string `json:"workDir,omitempty"` // file storage directory (empty = agentDir)
	// CronExpr is one or more newline-separated 5-field standard cron
	// expressions (M H DOM Mon DOW); multiple lines fire on the union of
	// their ticks. Empty = scheduling disabled. Validated via ValidateCronExpr; rejected
	// expressions never reach this field.
	CronExpr       string `json:"cronExpr"`
	TimeoutMinutes int    `json:"timeoutMinutes"` // max duration per cron run in minutes (0 = default 10, -1 = no timeout)
	// ResumeIdleMinutes is the idle-window threshold (in minutes) below
	// which kojo keeps an over-token-threshold claude session via --resume
	// instead of resetting. 0 = use defaultResumeIdleDuration (30 min).
	// claude-only; ignored by other backends.
	ResumeIdleMinutes int `json:"resumeIdleMinutes,omitempty"`
	// BackgroundMaxMinutes bounds how long a thread's session may keep
	// waiting for run_in_background tasks, measured from the end of the
	// thread's latest turn. 0 = default (2 hours).
	BackgroundMaxMinutes int `json:"backgroundMaxMinutes,omitempty"`
	// ThreadIdleMinutes controls how long an idle thread/keyed CLI process
	// stays alive between turns for fast follow-ups. 0 = default (10 min),
	// -1 = disabled (close after each turn), 1..1440 = explicit minutes.
	ThreadIdleMinutes int    `json:"threadIdleMinutes,omitempty"`
	SilentStart       string `json:"silentStart,omitempty"` // HH:MM — start of silent window (empty = no restriction)
	SilentEnd            string `json:"silentEnd,omitempty"`   // HH:MM — end of silent window (empty = no restriction)
	// NotifyDuringSilent controls whether the agent receives DM notifications
	// during silent hours. Existing agents default to true (backward compat);
	// new agents default to false.
	NotifyDuringSilent *bool `json:"notifyDuringSilent,omitempty"`
	// CronMessage is DEPRECATED. The canonical source for the
	// periodic check-in body is the agent_workspace_files row with
	// kind="checkin" (mirrored to <agentDir>/checkin.md). Manager.Load
	// migrates any value still present in legacy settings_json into
	// the workspace row and clears this field, so post-migration
	// reads always observe an empty string. The struct field is
	// retained strictly so settings_json round-trips through
	// agentToSettings without erroring on the unknown key for rows
	// written by older binaries.
	CronMessage string `json:"cronMessage,omitempty"`
	// Mission is a create-time transient: the task description from a
	// task-first AgentCreate. ensureAgentDir materialises it into the
	// seeded MEMORY.md as a "## Mission" section and clears the field,
	// so it is never persisted into settings_json (omitempty + zero
	// value). MEMORY.md is canonical from then on — the agent evolves
	// its own mission there.
	Mission   string `json:"mission,omitempty"`
	CreatedAt string `json:"createdAt"` // RFC3339
	UpdatedAt string `json:"updatedAt"` // RFC3339

	// LegacyIntervalMinutes is a transient field consumed by store.Load to
	// migrate the old `intervalMinutes` JSON key into CronExpr. Cleared
	// after normalization. Not written back: omitempty + zero value drops
	// it from any subsequent serialization.
	LegacyIntervalMinutes int `json:"intervalMinutes,omitempty"`

	// Legacy fields — consumed by store.Load for activeStart/activeEnd →
	// silentStart/silentEnd migration. Active hours are inverted to silent
	// hours: silentStart = old activeEnd, silentEnd = old activeStart.
	LegacyActiveStart string `json:"activeStart,omitempty"`
	LegacyActiveEnd   string `json:"activeEnd,omitempty"`

	// HasAvatar indicates whether a custom avatar blob is resolvable
	// for this agent (kojo://global/agents/<id>/avatar.<ext>; see
	// internal/agent/avatar.go). Populated by Manager.avatarMeta on
	// every Load / Get / Update from the blob body's presence on
	// disk — the value is true whenever the body file exists, even
	// in the rare case where the blob_refs cache row is stale or
	// missing (the slice-1 fs-only mode).
	HasAvatar bool `json:"hasAvatar"`
	// AvatarHash is a cache-bust value the Web UI appends to its
	// avatar URL (the AgentAvatar component embeds it AS-IS as
	// ?t=<hash>; no client-side URL-encoding). An opaque cache-bust
	// token from the API consumer's perspective; re-uploaded images
	// bust the browser cache without changing the agent id. Two
	// cases:
	//
	//   HasAvatar=true:  bare-hex sha256 of the blob body (the
	//                    strong "sha256:<hex>" ETag from blob_refs
	//                    with the prefix trimmed — the bare-hex
	//                    convention preserves the historical
	//                    AvatarHash format and keeps the query
	//                    parameter visually clean). Falls back
	//                    to a ModTime-derived hex when the
	//                    blob_refs row hasn't been backfilled
	//                    (slice-1 path / unit tests).
	//   HasAvatar=false: agent.UpdatedAt (an RFC3339 timestamp
	//                    that contains colons — the Web UI embeds
	//                    those literally in ?t=<value>; colons
	//                    are permitted in URI query values per
	//                    RFC 3986 so no escaping is required) —
	//                    applyAvatarMeta substitutes it so the
	//                    URL still busts caches across persona /
	//                    settings edits that re-render the SVG
	//                    fallback.
	AvatarHash string `json:"avatarHash,omitempty"`

	// PublicProfile is a short outward-facing description generated from persona.
	// Shared with other agents via the directory endpoint. Does not expose internal persona details.
	PublicProfile         string `json:"publicProfile,omitempty"`
	PublicProfileOverride bool   `json:"publicProfileOverride,omitempty"`

	// CustomBaseURL is the base URL for a custom Anthropic Messages API endpoint
	// (e.g., llama-server). Only used by the custom-* tools.
	CustomBaseURL string `json:"customBaseURL,omitempty"`

	// AllowedTools is a whitelist of tool names forwarded to a custom endpoint.
	// If non-empty, only listed tools are forwarded.
	// If empty, all tools are forwarded.
	AllowedTools []string `json:"allowedTools,omitempty"`

	// AllowProtectedPaths lists protected directory names (claude, git, husky)
	// for which Edit/Write/MultiEdit prompts should be suppressed. Recent
	// claude-code versions guard these dirs even under bypassPermissions —
	// explicit permissions.allow rules are the only bypass.
	AllowProtectedPaths []string `json:"allowProtectedPaths,omitempty"`

	// ThinkingMode controls reasoning/thinking for the custom-bare backend.
	// "on" = enable, "off" = disable, "" = server default.
	ThinkingMode string `json:"thinkingMode,omitempty"`

	// ResponseLanguage is the free-text language the agent replies in
	// ("日本語", "English", "関西弁の日本語", ...). "" = auto (match the
	// user's language). Validated/normalized by NormalizeResponseLanguage
	// and rendered into the system prompt by responseLanguageDirective.
	// Lives in settings_json so it travels with the agent row on
	// peer_agent_sync; the holder that builds the prompt always sees it.
	ResponseLanguage string `json:"responseLanguage,omitempty"`

	// SlackBot is the built-in Slack bot's configuration as an older
	// kojo stored it. Read by the migration to the slack extension
	// package and cleared once that has run; no API sets it.
	SlackBot *SlackBotConfig `json:"slackBot,omitempty"`

	// TTS holds per-agent text-to-speech configuration. Nil = TTS disabled
	// (no synthesize/playback). The header toggle in the chat view is a
	// session-level UI preference and lives in localStorage; this struct
	// only governs voice/style/model when a synthesize call actually runs.
	TTS *TTSConfig `json:"tts,omitempty"`

	// LastMessage is a preview of the most recent message (for list display).
	LastMessage *MessagePreview `json:"lastMessage,omitempty"`

	// LastMessageAt is the epoch-millis timestamp of the most recent
	// message. Millisecond precision (unlike LastMessage.Timestamp's
	// seconds-resolution RFC3339 string) so the dashboard can order the
	// agent list by most-recent activity without same-second ties
	// reshuffling on every reload. Zero when the agent has no messages;
	// such agents sort last (by CreatedAt) in the UI.
	LastMessageAt int64 `json:"lastMessageAt,omitempty"`

	// Archived is true when the agent has been archived via DELETE
	// /api/v1/agents/{id}?archive=true. Archived agents retain most on-disk
	// data (agent dir, credentials, notify tokens, messages, memory) but
	// have all runtime activity stopped: cron, notify polling, one-shot
	// chats, extension services, and inbound chats are refused with ErrAgentArchived.
	// Group DM memberships are an exception — they are removed on archive
	// (2-person groups are dissolved) and NOT restored on Unarchive.
	// Restored via POST /api/v1/agents/{id}/unarchive.
	Archived bool `json:"archived,omitempty"`
	// ArchivedAt is the RFC3339 timestamp when Archived was last set.
	// Cleared on unarchive.
	ArchivedAt string `json:"archivedAt,omitempty"`

	// Privileged grants the agent the ability to delete/reset other agents
	// (but NOT to fork or read their full record — those need the
	// stronger OwnerDeputy grant below). Owner-only mutation —
	// the API strips this field from PATCH bodies and exposes a dedicated
	// POST /api/v1/agents/{id}/privilege handler instead.
	Privileged bool `json:"privileged,omitempty"`

	// OwnerDeputy makes the agent the Owner's stand-in over OTHER
	// agents: everything Privileged grants, plus create, fork, full
	// record reads, PATCH, and writes to their persona / user.md /
	// status / anchor / MEMORY.md / memory entries. It is strictly
	// stronger than Privileged but kept as its own flag: the two are
	// granted independently, and only Privileged carries the
	// restart-the-server power (auth.Principal.CanRestartServer).
	//
	// The grant never widens what the holder may do to ITSELF — a
	// deputy still cannot flip its own privileged / ownerDeputy bits or
	// disabledInjections, and cannot fork itself, so the flag is not a
	// self-elevation path.
	// Owner-only mutation via POST /api/v1/agents/{id}/owner-deputy;
	// the API strips the field from PATCH bodies.
	OwnerDeputy bool `json:"ownerDeputy,omitempty"`

	// DeviceSwitchEnabled gates whether the §3.7 device-switch skill
	// (kojo-switch-device) gets installed into the agent's .claude/skills
	// directory. Nil = use the default (true) — agents created before
	// the field landed default to enabled. Operator may disable per-
	// agent via PATCH; the skill file is removed on the next chat
	// prepare. The toggle is checked alongside peer count: a single-
	// node install (no other peers registered) suppresses the skill
	// regardless of this flag because there's nothing to switch to.
	DeviceSwitchEnabled *bool `json:"deviceSwitchEnabled,omitempty"`

	// CodexApps gates the codex CLI's "apps" feature (ChatGPT connectors /
	// remote plugins surfaced as the codex_apps MCP) for the codex and
	// custom-codex backends. Nil = per-tool default (see
	// IsCodexAppsEnabled): on for codex, off for custom-codex — a custom
	// endpoint gets every connector tool definition inlined into each
	// request (no deferred loading), which alone can exhaust a local
	// model's context window, and the connectors would route data to the
	// operator's ChatGPT account from an agent meant to stay local.
	CodexApps *bool `json:"codexApps,omitempty"`

	// MaxOutputTokens is the maxOutputTokens OpenCode sends to Gemini for
	// the gemini backend (headless turns and PTY sessions). 0 = default
	// (GeminiDefaultMaxOutputTokens). Persisted inside
	// agents.settings_json — absent key decodes to 0, no migration.
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`

	// LastTransferSkips records the session files the most recent
	// inbound §3.7 device-switch transfer skipped (oversized JSONL,
	// unreadable codex ref, …). Stamped into settings_json by the
	// target's applyPeerAgentSync — cleared on a clean transfer —
	// so the owner UI can show a "skipped during transfer" notice.
	LastTransferSkips []SkippedSessionFile `json:"lastTransferSkips,omitempty"`
	// LastTransferSkipsGeneration identifies the transfer that produced the
	// visible warning. Derived from the orchestrator op_id (or a stable legacy
	// hash for rows written before generation tracking) and never persisted as
	// an Agent field. The dismiss API uses it as a compare-and-set token so an
	// old dashboard cannot acknowledge a newer transfer's warning.
	LastTransferSkipsGeneration string `json:"lastTransferSkipsGeneration,omitempty"`

	// HolderPeer is set only for agents that live on a remote peer
	// (i.e. the agent's agent_locks.holder_peer != local peer). The
	// Manager.List path populates this for agents whose runtime was
	// released via §3.7 device-switch; the field is empty for
	// locally-managed agents. The UI uses it to show a "remote"
	// indicator and route chat traffic through the WS proxy.
	HolderPeer string `json:"holderPeer,omitempty"`
	// HolderPeerName is the human-friendly name of HolderPeer,
	// resolved from peer_registry at list time so the dashboard
	// doesn't have to do its own lookup. Empty when HolderPeer is
	// empty or the registry has no row for the holder (a race
	// against decommission, or a freshly switched-to peer that
	// hasn't broadcast its registration yet).
	HolderPeerName string `json:"holderPeerName,omitempty"`
	// DisabledInjections is the set of context-injection section keys
	// the Owner has switched off for this agent. Empty / absent = all
	// sections enabled (the historical behavior). Keys are validated
	// against validInjectionKeys on PATCH; see InjectionDisabled for
	// the read side. Persisted inside agents.settings_json like every
	// other per-agent setting — no schema migration required, absent
	// key decodes to nil.
	//
	// Owner-only on the API surface: handleUpdateAgent rejects a PATCH
	// body carrying this field from a non-Owner principal, because
	// toggling injections changes the agent's capability surface.
	DisabledInjections []string `json:"disabledInjections,omitempty"`

	// HolderPeerStatus mirrors peer_registry.status for HolderPeer at
	// list/read time so the UI can grey out chat (and surface an
	// "offline" banner) without a second round-trip to /api/v1/peers.
	// One of "online" / "offline" / "degraded". Empty when HolderPeer
	// is empty or the registry has no row for the holder.
	HolderPeerStatus string `json:"holderPeerStatus,omitempty"`

	// Busy is a runtime-only flag set by Manager.List when the agent has
	// an in-flight interactive/cron chat (see Manager.IsBusy). Never
	// persisted — stripped from settings_json on Save and Load like the
	// holder* fields. The dashboard folds it into its "N running" figure
	// so a chatting agent registers even when no terminal session is up.
	Busy bool `json:"busy,omitempty"`

	// AwaitingAnswer is a runtime-only flag set by Manager.List when the
	// agent's running turn has raised an AskUserQuestion prompt that is
	// still unanswered (see Manager.HasPendingQuestion). Never persisted —
	// stripped from settings_json on Save and Load like Busy and the
	// holder* fields. The dashboard highlights the agent row so a
	// blocked-on-human turn is obvious at a glance.
	AwaitingAnswer bool `json:"awaitingAnswer,omitempty"`

	// Attention is a runtime-only flag raised by the agent itself via
	// POST /agents/{id}/attention when it wants the operator to look at
	// this agent — the non-blocking counterpart to AwaitingAnswer: the
	// turn does NOT wait for a human, it just highlights the row in the
	// dashboard. Multiple raises stack until the operator dismisses them
	// in the agent's chat, or the agent retracts them (both via DELETE).
	// Never persisted — stripped from settings_json on Save and Load like
	// Busy / AwaitingAnswer.
	Attention bool `json:"attention,omitempty"`

	// AttentionReason is the optional one-line note supplied with the
	// latest raise, shown next to the highlight and in the chat toast, so
	// the operator knows what the agent wants. Runtime-only, same
	// lifecycle as Attention.
	AttentionReason string `json:"attentionReason,omitempty"`

	// AttentionAt is the unix-millis timestamp of the latest raise, so
	// the UI can render "3分前" next to the pill. Runtime-only, same
	// lifecycle as Attention.
	AttentionAt int64 `json:"attentionAt,omitempty"`

	// AttentionCount is the number of stacked outstanding pages for this
	// agent. Runtime-only, same lifecycle as Attention.
	AttentionCount int `json:"attentionCount,omitempty"`
}

// ShouldNotifyDuringSilent returns whether the agent should receive DM
// notifications while in silent hours. Existing agents with a nil pointer
// default to true for backward compatibility; new agents default to false.
func (a *Agent) ShouldNotifyDuringSilent() bool {
	if a.NotifyDuringSilent == nil {
		return true // backward compat
	}
	return *a.NotifyDuringSilent
}

// IsDeviceSwitchEnabled reports whether the §3.7 device-switch skill
// should be installed for this agent. Nil pointer = default true so
// agents predating the field, and operators who never touched the
// toggle, get the skill auto-installed. A peer count of zero (single-
// node install) still suppresses the file — see SyncDeviceSwitchSkill.
func (a *Agent) IsDeviceSwitchEnabled() bool {
	if a == nil || a.DeviceSwitchEnabled == nil {
		return true
	}
	return *a.DeviceSwitchEnabled
}

// IsCodexAppsEnabled reports whether the codex CLI's "apps" feature
// (ChatGPT connectors) should stay enabled for this agent. An explicit
// CodexApps wins; nil falls back to the per-tool default: enabled for the
// stock codex backend (CLI default, unchanged behaviour), disabled for
// custom-codex. Meaningless for non-codex tools.
func (a *Agent) IsCodexAppsEnabled() bool {
	if a == nil {
		return false
	}
	if a.CodexApps != nil {
		return *a.CodexApps
	}
	return NormalizeToolName(a.Tool) == ToolCodex
}

// ResumeIdleDuration returns the configured idle window for keeping an
// over-token-threshold claude session via --resume. ResumeIdleMinutes==0
// (unset) maps to defaultResumeIdleDuration (30 min). Values outside the
// validated range (e.g. left over from a hand-edited agents.json or a
// future schema) also fall back to the default — the API layer's
// validation must not be the only line of defence.
func (a *Agent) ResumeIdleDuration() time.Duration {
	if a == nil || !ValidResumeIdle(a.ResumeIdleMinutes) || a.ResumeIdleMinutes <= 0 {
		return defaultResumeIdleDuration
	}
	return time.Duration(a.ResumeIdleMinutes) * time.Minute
}

// BackgroundLingerMax returns the per-agent cap on waiting for background
// tasks, or 0 when unset/invalid (the caller then applies its default).
func (a *Agent) BackgroundLingerMax() time.Duration {
	if a == nil || !ValidBackgroundMax(a.BackgroundMaxMinutes) || a.BackgroundMaxMinutes <= 0 {
		return 0
	}
	return time.Duration(a.BackgroundMaxMinutes) * time.Minute
}

// ThreadIdleTimeout returns how long an idle thread/keyed persistent process
// stays alive between turns. Returns 0 when disabled (ThreadIdleMinutes == -1).
func (a *Agent) ThreadIdleTimeout() time.Duration {
	if a == nil || !ValidThreadIdle(a.ThreadIdleMinutes) || a.ThreadIdleMinutes == 0 {
		return defaultThreadIdleTimeout
	}
	if a.ThreadIdleMinutes < 0 {
		return 0
	}
	return time.Duration(a.ThreadIdleMinutes) * time.Minute
}

// MessagePreview is a short summary for agent list display.
type MessagePreview struct {
	Content   string `json:"content"`
	Role      string `json:"role"`
	Timestamp string `json:"timestamp"`
}

// lastMessageMillis returns the epoch-millis timestamp for a message used
// as an agent's last-activity marker. Prefers the store-record millis
// (CreatedAtMillis) and falls back to parsing the seconds-resolution
// RFC3339 Timestamp for messages that never round-tripped through a store
// record (e.g. freshly synthesized chat-done previews). Zero for nil.
func lastMessageMillis(m *Message) int64 {
	if m == nil {
		return 0
	}
	if m.CreatedAtMillis != 0 {
		return m.CreatedAtMillis
	}
	return parseAgentRFC3339Millis(m.Timestamp)
}

// DirectoryEntry is the minimal public info shared with other agents.
type DirectoryEntry struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	PublicProfile string `json:"publicProfile"`
}

// AgentConfig is the request body for creating an agent.
type AgentConfig struct {
	Name    string `json:"name"`
	Persona string `json:"persona"`
	// Mission is the optional task description from the task-first
	// create flow. Seeded into the new agent's MEMORY.md as a
	// "## Mission" section (see ensureAgentDir); not a persisted
	// agent setting.
	Mission       string `json:"mission"`
	Model         string `json:"model"`
	Effort        string `json:"effort"`
	Tool          string `json:"tool"`
	CustomBaseURL string `json:"customBaseURL"`
	// CustomAPIKey is accepted only on creation and stored in the encrypted
	// credential database. It is never copied onto Agent or serialized back.
	CustomAPIKey string `json:"customApiKey"`
	ThinkingMode string `json:"thinkingMode"`
	WorkDir      string `json:"workDir"`
	// CronExpr is the 5-field cron expression (or newline-separated list of
	// them) for periodic check-ins.
	// nil    = use default ("*/30 * * * *" with per-agent offset).
	// ""     = scheduling explicitly disabled.
	// other  = validated via ValidateCronExpr.
	CronExpr *string `json:"cronExpr"`
	// LegacyIntervalMinutes catches old clients still posting the pre-CronExpr
	// `intervalMinutes` field so we can reject the request with a clear error
	// instead of silently dropping the value (Go's default Unmarshal behaviour
	// for unknown fields). Validated in newAgent / Manager.Update.
	LegacyIntervalMinutes *int `json:"intervalMinutes,omitempty"`
	TimeoutMinutes        *int `json:"timeoutMinutes"` // nil/-1 = no timeout (default for new agents), 0 = legacy 10-min default
	// ResumeIdleMinutes overrides the per-agent claude --resume idle window.
	// nil/0 = use defaultResumeIdleDuration (30 min).
	ResumeIdleMinutes *int `json:"resumeIdleMinutes"`
	// BackgroundMaxMinutes overrides the background-task wait cap.
	// nil/0 = default (2 hours).
	BackgroundMaxMinutes *int `json:"backgroundMaxMinutes"`
	// ThreadIdleMinutes overrides how long idle thread processes stay alive.
	// nil/0 = default (10 min), -1 = disabled.
	ThreadIdleMinutes *int    `json:"threadIdleMinutes"`
	SilentStart       *string `json:"silentStart"` // HH:MM or empty
	SilentEnd            *string `json:"silentEnd"`          // HH:MM or empty
	NotifyDuringSilent   *bool   `json:"notifyDuringSilent"` // nil = use default (false for new)
	CronMessage          *string `json:"cronMessage"`        // nil/empty = use default trailing instruction
	// DeviceSwitchEnabled gates the kojo-switch-device skill. nil =
	// default (true). Persisted into Agent.DeviceSwitchEnabled with
	// no normalization so the "default" semantic survives schema
	// evolution.
	DeviceSwitchEnabled *bool `json:"deviceSwitchEnabled"`
	// CodexApps toggles the codex CLI "apps" feature. nil = per-tool
	// default (see Agent.IsCodexAppsEnabled).
	CodexApps *bool `json:"codexApps"`
	// MaxOutputTokens: gemini maxOutputTokens; nil/0 = default.
	MaxOutputTokens *int `json:"maxOutputTokens"`
}

// AgentUpdateConfig is the request body for PATCH updates.
// Pointer fields distinguish "not provided" (nil) from "set to zero".
type AgentUpdateConfig struct {
	// expectModel makes the write conditional on the current tool/model/
	// effort (the agent-driven model switch). Never set from JSON.
	expectModel *ModelSwitchTarget `json:"-"`

	Name                  *string `json:"name"`
	Persona               *string `json:"persona"`
	PublicProfile         *string `json:"publicProfile"`
	PublicProfileOverride *bool   `json:"publicProfileOverride"`
	Model                 *string `json:"model"`
	Effort                *string `json:"effort"`
	Tool                  *string `json:"tool"`
	WorkDir               *string `json:"workDir"`
	CronExpr              *string `json:"cronExpr"`
	// LegacyIntervalMinutes mirrors the AgentConfig field — catches old clients
	// still PATCH-ing intervalMinutes so we can reject with a clear error.
	LegacyIntervalMinutes *int    `json:"intervalMinutes,omitempty"`
	TimeoutMinutes        *int    `json:"timeoutMinutes"`
	ResumeIdleMinutes     *int    `json:"resumeIdleMinutes"`
	BackgroundMaxMinutes  *int    `json:"backgroundMaxMinutes"`
	ThreadIdleMinutes     *int    `json:"threadIdleMinutes"`
	SilentStart           *string `json:"silentStart"`
	SilentEnd             *string `json:"silentEnd"`
	NotifyDuringSilent    *bool   `json:"notifyDuringSilent"`
	// CronMessage follows the standard *string PATCH convention used by every
	// other field on this struct: nil/omitted = leave unchanged, "" = clear
	// back to the built-in default trailing instruction.
	CronMessage   *string `json:"cronMessage"`
	CustomBaseURL *string `json:"customBaseURL"`
	ThinkingMode  *string `json:"thinkingMode"`
	// ResponseLanguage: nil = leave as-is, "" = auto, otherwise a
	// free-text language name (NormalizeResponseLanguage). Holder-only:
	// see hub_local_update.go.
	ResponseLanguage    *string   `json:"responseLanguage"`
	AllowedTools        []string  `json:"allowedTools"`
	AllowProtectedPaths *[]string `json:"allowProtectedPaths"`
	// TTS replaces the entire TTSConfig when non-nil. Pass an explicit
	// {enabled:false} to keep the field but disable synthesis; pass a
	// fully-populated struct to enable.
	TTS *TTSConfig `json:"tts,omitempty"`
	// DeviceSwitchEnabled toggles the kojo-switch-device skill. nil
	// in the body = "not provided; leave as-is"; explicit true/false
	// overwrites the agent's flag. The next prepareChat / skill sync
	// installs or removes the SKILL.md accordingly.
	DeviceSwitchEnabled *bool `json:"deviceSwitchEnabled"`
	// DisabledInjections replaces the whole set when non-nil; pass an
	// empty array to re-enable everything. Settable by the Owner, or by
	// an owner-deputy acting on ANOTHER agent — never self-PATCHable
	// (enforced at the HTTP handler). Keys validated via
	// ValidateDisabledInjections.
	DisabledInjections *[]string `json:"disabledInjections"`
	// CodexApps toggles the codex CLI "apps" feature (ChatGPT
	// connectors) for codex / custom-codex. nil = "not provided; leave
	// as-is"; explicit true/false overwrites. Holder-only: it changes
	// the app-server launch flags of the live backend.
	CodexApps *bool `json:"codexApps"`
	// MaxOutputTokens sets the gemini backend's maxOutputTokens. nil =
	// "not provided; leave as-is"; 0 = reset to default
	// (GeminiDefaultMaxOutputTokens); 1..GeminiMaxOutputTokensLimit
	// otherwise. Holder-only: it changes the OpenCode config written on
	// the holder each turn.
	MaxOutputTokens *int `json:"maxOutputTokens"`
}

// Context-injection section keys togglable via Agent.DisabledInjections.
const (
	InjectionUserContext        = "user_context"        // user.md block in the system prompt
	InjectionMemoryMD           = "memory_md"           // Current MEMORY.md injected block
	InjectionCredentials        = "credentials"         // credentials pointer + warnings
	InjectionGroupDM            = "groupdm"             // Group DM section (memberships + guide pointer)
	InjectionTodoAPI            = "todo_api"            // todo guide pointer + Active Todos in volatile context
	InjectionAttachments        = "attachments"         // attachment staging pointer
	InjectionStatus             = "status"              // Your Status section
	InjectionDiaryNotes         = "diary_notes"         // deprecated no-op: the diary block went with the pre-compaction summarizer; still accepted so stored configs validate
	InjectionMemorySearch       = "memory_search"       // Relevant Memory block in volatile context
	InjectionRecentConversation = "recent_conversation" // session-resume transcript fallback
	InjectionPersonaAnchor      = "persona_anchor"      // persona anchor block appended after volatile context
	InjectionCallUser           = "call_user"           // non-blocking "page the operator" contract
)

var validInjectionKeys = map[string]bool{
	InjectionUserContext:        true,
	InjectionMemoryMD:           true,
	InjectionCredentials:        true,
	InjectionGroupDM:            true,
	InjectionTodoAPI:            true,
	InjectionAttachments:        true,
	InjectionStatus:             true,
	InjectionDiaryNotes:         true,
	InjectionMemorySearch:       true,
	InjectionRecentConversation: true,
	InjectionPersonaAnchor:      true,
	InjectionCallUser:           true,
	// Removed toggle, accepted as a no-op: the settings form sends a stored
	// list back whole, so rejecting the key would block every save.
	"model_switch_info": true,
}

// ValidInjectionKey reports whether key is a known injection section.
func ValidInjectionKey(key string) bool { return validInjectionKeys[key] }

// ValidateDisabledInjections rejects unknown keys so a typo'd PATCH
// fails loudly instead of silently never disabling anything.
func ValidateDisabledInjections(keys []string) error {
	for _, k := range keys {
		if !ValidInjectionKey(k) {
			return fmt.Errorf("unknown injection key: %q", k)
		}
	}
	return nil
}

// normalizeDisabledInjections dedupes while preserving order so the
// persisted set stays minimal and stable.
func normalizeDisabledInjections(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// InjectionDisabled reports whether the given context-injection section
// is switched off for this agent. Nil agent / empty set = enabled.
func (a *Agent) InjectionDisabled(key string) bool {
	if a == nil {
		return false
	}
	for _, k := range a.DisabledInjections {
		if k == key {
			return true
		}
	}
	return false
}

func generateID() string {
	return generatePrefixedID("ag_")
}

// maxMissionBytes caps the create-time task description. The text is
// seeded verbatim into MEMORY.md (injected into every system prompt),
// so an unbounded value would bloat the prompt and the memory DB row.
// 64 KiB is far beyond any legitimate task brief.
const maxMissionBytes = 64 << 10

func newAgent(cfg AgentConfig) (*Agent, error) {
	// Reject pre-CronExpr clients up front so a stale mobile build doesn't
	// silently land an agent with the default schedule when it intended to
	// pick a specific interval.
	if cfg.LegacyIntervalMinutes != nil {
		return nil, fmt.Errorf("%w: intervalMinutes is no longer supported; use cronExpr",
			ErrInvalidCronExpr)
	}
	now := time.Now().Format(time.RFC3339)
	id := generateID()

	// Resolve cron expression. nil = pick the legacy 30-minute default with
	// the deterministic per-agent offset; "" = scheduling disabled; else
	// validate, then expand any "@preset:N" sentinel into a real cron
	// expression with the per-agent offset baked in (so a 3h preset doesn't
	// fire every agent at :00).
	var cronExpr string
	if cfg.CronExpr == nil {
		cronExpr = intervalToCronExpr(30, id)
	} else {
		cronExpr = *cfg.CronExpr
		if err := ValidateCronExpr(cronExpr); err != nil {
			return nil, err
		}
		cronExpr = ResolveCronPreset(cronExpr, id)
	}

	timeoutMin := -1 // default for new agents: no timeout
	if cfg.TimeoutMinutes != nil {
		timeoutMin = *cfg.TimeoutMinutes
	}
	if !ValidTimeout(timeoutMin) {
		return nil, fmt.Errorf("unsupported timeout: %d minutes", timeoutMin)
	}
	resumeIdleMin := 0 // default (= 30 min at runtime)
	if cfg.ResumeIdleMinutes != nil {
		resumeIdleMin = *cfg.ResumeIdleMinutes
	}
	if !ValidResumeIdle(resumeIdleMin) {
		return nil, fmt.Errorf("unsupported resumeIdle: %d minutes", resumeIdleMin)
	}
	bgMaxMin := 0 // default (= 2 hours at runtime)
	if cfg.BackgroundMaxMinutes != nil {
		bgMaxMin = *cfg.BackgroundMaxMinutes
	}
	if !ValidBackgroundMax(bgMaxMin) {
		return nil, fmt.Errorf("unsupported backgroundMax: %d minutes", bgMaxMin)
	}
	threadIdleMin := 0 // default (= 10 min at runtime)
	if cfg.ThreadIdleMinutes != nil {
		threadIdleMin = *cfg.ThreadIdleMinutes
	}
	if !ValidThreadIdle(threadIdleMin) {
		return nil, fmt.Errorf("unsupported threadIdle: %d minutes", threadIdleMin)
	}
	var silentStart, silentEnd string
	if cfg.SilentStart != nil {
		silentStart = *cfg.SilentStart
	}
	if cfg.SilentEnd != nil {
		silentEnd = *cfg.SilentEnd
	}
	// New agents default to false (don't receive DM during silent).
	var notifyDuringSilent *bool
	if cfg.NotifyDuringSilent != nil {
		notifyDuringSilent = cfg.NotifyDuringSilent
	} else {
		f := false
		notifyDuringSilent = &f
	}
	var cronMessage string
	if cfg.CronMessage != nil {
		v, err := validateCronMessage(*cfg.CronMessage)
		if err != nil {
			return nil, err
		}
		cronMessage = v
	}
	if err := ValidSilentHours(silentStart, silentEnd); err != nil {
		return nil, err
	}
	if len(cfg.Mission) > maxMissionBytes {
		return nil, fmt.Errorf("mission exceeds %d bytes", maxMissionBytes)
	}
	cfg.Model = normalizeRetiredGrokModel(cfg.Tool, cfg.Model)
	if !ValidToolModelEffort(cfg.Tool, cfg.Model, cfg.Effort) {
		return nil, fmt.Errorf("unsupported effort level %q for model %q", cfg.Effort, cfg.Model)
	}
	if ToolRequiresCustomBaseURL(cfg.Tool) && cfg.CustomBaseURL == "" {
		return nil, fmt.Errorf("customBaseURL is required for %s tool", cfg.Tool)
	}
	if NormalizeToolName(cfg.Tool) == ToolPi && strings.TrimSpace(cfg.CustomBaseURL) != "" {
		if err := ValidatePiCustomConfig(cfg.CustomBaseURL, cfg.Model); err != nil {
			return nil, err
		}
	}
	if !ValidThinkingMode(cfg.ThinkingMode) {
		return nil, fmt.Errorf("unsupported thinkingMode: %q", cfg.ThinkingMode)
	}
	maxOut := 0
	if cfg.MaxOutputTokens != nil {
		if !ValidMaxOutputTokens(*cfg.MaxOutputTokens) {
			return nil, fmt.Errorf("unsupported maxOutputTokens: %d (must be 0..%d)", *cfg.MaxOutputTokens, PiMaxOutputTokensLimit)
		}
		maxOut = *cfg.MaxOutputTokens
	}
	if cfg.WorkDir != "" {
		if !filepath.IsAbs(cfg.WorkDir) {
			return nil, fmt.Errorf("workDir must be an absolute path: %s", cfg.WorkDir)
		}
		// Self-heal the portable default workspace path (§3.7
		// device-switch target) so a fresh agent created against
		// that path doesn't 400 on the os.Stat below. No-op for
		// any other workDir.
		if merr := EnsureAgentWorkspaceDirIfDefault(cfg.WorkDir, id); merr != nil {
			return nil, fmt.Errorf("create agent workspace dir: %w", merr)
		}
		if info, err := os.Stat(cfg.WorkDir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("workDir does not exist or is not a directory: %s", cfg.WorkDir)
		}
	}
	a := &Agent{
		ID:                   id,
		Name:                 cfg.Name,
		Persona:              cfg.Persona,
		Mission:              strings.TrimSpace(cfg.Mission),
		Model:                cfg.Model,
		Effort:               cfg.Effort,
		Tool:                 cfg.Tool,
		CustomBaseURL:        cfg.CustomBaseURL,
		ThinkingMode:         NormalizeThinkingMode(cfg.ThinkingMode),
		WorkDir:              cfg.WorkDir,
		CronExpr:             cronExpr,
		TimeoutMinutes:       timeoutMin,
		ResumeIdleMinutes:    resumeIdleMin,
		BackgroundMaxMinutes: bgMaxMin,
		ThreadIdleMinutes:    threadIdleMin,
		SilentStart:          silentStart,
		SilentEnd:            silentEnd,
		NotifyDuringSilent:   notifyDuringSilent,
		CronMessage:          cronMessage,
		// DeviceSwitchEnabled stays nil here when the caller didn't
		// provide one — IsDeviceSwitchEnabled() returns true for nil
		// so a fresh agent gets the skill auto-installed without
		// stamping a sentinel into the row.
		DeviceSwitchEnabled: cfg.DeviceSwitchEnabled,
		CodexApps:           cfg.CodexApps,
		MaxOutputTokens:     maxOut,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if a.Tool == "" {
		a.Tool = ToolClaude
	}
	// Accept the pre-rename identifiers on the API and store the current
	// name, so callers pinned to an old client keep working while the DB
	// only ever gains canonical values.
	// Preserve legacy gemini / gemini-api empty model default before normalizing
	// to ToolPi (whose own default is Anthropic Claude).
	if (a.Tool == "gemini" || a.Tool == "gemini-api") && a.Model == "" && a.CustomBaseURL == "" {
		a.Model = GeminiDefaultModel
	}
	a.Tool = NormalizeToolName(a.Tool)
	// Only the claude backend gets a hard-coded model fallback. For every
	// other tool an empty model means "backend CLI default" (the option
	// ModelPicker always renders), and stamping "sonnet" onto a
	// codex/grok/custom-* agent would hand that CLI a model id it does
	// not serve.
	if a.Model == "" && a.Tool == ToolClaude {
		a.Model = "sonnet"
	}
	return a, nil
}

// normalizeTimestamp converts any RFC3339 timestamp to local time.
// This ensures that older UTC timestamps (e.g. "...Z") are displayed
// in the server's local timezone, consistent with newly generated ones.
func normalizeTimestamp(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format(time.RFC3339)
}
