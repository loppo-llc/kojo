package agent

// Backend tool identifiers stored in Agent.Tool and accepted by the API.
//
// The "custom-*" backends talk to a user-supplied endpoint
// (Agent.CustomBaseURL) and differ in what drives the conversation:
//
//   - ToolCustomClaude: the claude CLI with ANTHROPIC_BASE_URL pointed at an
//     Anthropic Messages API compatible server. Full tools / sessions / skills.
//   - ToolCustomCodex:  the codex CLI with a `model_providers.*` override
//     pointed at an OpenAI-compatible server. Full tools / sessions.
//   - ToolCustomBare:   kojo speaks OpenAI-compatible HTTP to the endpoint
//     directly, with no CLI in between. No tools, no session, no skills —
//     every turn is a stateless [system, user] request.
//
// ToolPi drives the Pi coding agent CLI (`pi`, @earendil-works/pi-coding-agent)
// over RPC mode for API-key backed providers: Anthropic, Google Gemini, and
// whitelisted OpenAI-compatible custom providers (when Agent.CustomBaseURL is
// set to a preset in pi_presets.go).
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
	ToolGrok   = "grok"
	// ToolPi runs API-key backed models (Anthropic, Google Gemini, and
	// whitelisted custom OpenAI-compatible providers) through Pi (`pi`).
	ToolPi = "pi"
	// ToolGeminiAgy drives the Antigravity CLI (`agy`, the successor of
	// Google's gemini-cli), signed in with the operator's Google account.
	ToolGeminiAgy    = "gemini-agy"
	ToolCustomClaude = "custom-claude"
	ToolCustomCodex  = "custom-codex"
	ToolCustomBare   = "custom-bare"
)

// isPiTool reports whether the backend runs Pi (`pi`) and therefore owns
// the agent's .pi-home (sessions, refs, skills).
func isPiTool(tool string) bool {
	return NormalizeToolName(tool) == ToolPi
}

// legacyToolNames maps pre-rename / retired identifiers onto their current
// equivalents. Old values are still accepted on the API and migrated on the
// store's read path (normalizeAgent), so existing agents keep working without
// a manual migration step.
//
// "gemini", "gemini-api", and "custom-opencode" all migrated onto ToolPi when
// kojo replaced OpenCode with Pi.
var legacyToolNames = map[string]string{
	"custom":          ToolCustomClaude,
	"llama.cpp":       ToolCustomBare,
	"gemini":          ToolPi,
	"gemini-api":      ToolPi,
	"custom-opencode": ToolPi,
}

// NormalizeToolName rewrites a legacy tool identifier to its current name.
// Unknown / already-current values pass through untouched — validation of
// the value itself happens elsewhere (backend lookup).
func NormalizeToolName(tool string) string {
	if cur, ok := legacyToolNames[tool]; ok {
		return cur
	}
	return tool
}

// ToolRequiresCustomBaseURL reports whether the backend cannot run without
// Agent.CustomBaseURL. ToolPi accepts an optional CustomBaseURL (empty means
// built-in Anthropic / Google; non-empty selects a whitelisted custom preset).
func ToolRequiresCustomBaseURL(tool string) bool {
	switch NormalizeToolName(tool) {
	case ToolCustomClaude, ToolCustomCodex, ToolCustomBare:
		return true
	default:
		return false
	}
}

// toolHasAgenticTools reports whether the backend gives the agent a
// tool-calling harness (file read/write, shell, MCP) during a turn.
//
// Only ToolCustomBare is false: kojo posts a single stateless chat
// completion to the endpoint, so the model can neither read its memory
// files nor curl kojo's API. buildSystemPrompt uses this to drop every
// instruction that presupposes a tool call — see buildSystemPrompt's
// slim path.
func toolHasAgenticTools(tool string) bool {
	return NormalizeToolName(tool) != ToolCustomBare
}
