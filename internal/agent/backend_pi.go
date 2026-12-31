package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/atomicfile"
	"github.com/loppo-llc/kojo/internal/proctree"
)

// The "pi" tool runs API-key backed models (Anthropic, Google Gemini, and
// whitelisted OpenAI-compatible custom providers) through the Pi coding agent
// CLI (`pi`, @earendil-works/pi-coding-agent) over RPC mode (`pi --mode rpc`).
//
// Security / Isolation:
//   - Every agent gets its own Pi home under <agentDir>/.pi-home (holding
//     sessions/ and kojo/ metadata). Per-turn / keyed runs use a short-lived
//     --agent-dir under .pi-home/kojo/turn-* and share --session-dir so they
//     never race the persistent main-chat process's config files.
//   - Real API keys never enter the Pi subprocess environment. Instead, kojo
//     runs a loopback HTTP relay (pi_relay.go) that injects x-api-key /
//     x-goog-api-key / Authorization: Bearer upstream, and writes the relay
//     URL + apiKey:"dummy" into models.json. Neither LLM-invoked bash tools
//     nor stdio MCP servers ever see the real key.
//   - Pi is invoked with --offline --no-approve --no-context-files
//     --no-extensions --no-skills --no-prompt-templates --no-themes so no
//     operator-global (~/.pi) or workspace-local (.pi, AGENTS.md, CLAUDE.md)
//     config leaks into the agent. MCP is explicitly enabled via
//     `-e builtin:mcp` only when MCP servers are configured (else `--no-mcp`),
//     and kojo-managed skills are passed explicitly via `--skill`.

const (
	// PiDefaultModel is the built-in default model when a ToolPi agent has
	// no model set and no CustomBaseURL.
	PiDefaultModel = "claude-sonnet-5-6"

	// GeminiDefaultModel is retained for legacy gemini / gemini-api migration
	// and Gemini pricing fallback.
	GeminiDefaultModel = "gemini-4-argon"

	// Output token caps. Anthropic Claude 5.x supports 128k output tokens;
	// Google Gemini 4.x supports 65536.
	PiMaxOutputTokensLimit       = 128000
	GeminiDefaultMaxOutputTokens = 65536
	GeminiMaxOutputTokensLimit   = 65536
)

// ValidMaxOutputTokens reports whether v is acceptable on PATCH/create (0 = default).
func ValidMaxOutputTokens(v int) bool { return v >= 0 && v <= PiMaxOutputTokensLimit }

// EffectiveGeminiMaxOutputTokens clamps a stored maxOutputTokens setting to
// Google Gemini's 65536-token ceiling.
func EffectiveGeminiMaxOutputTokens(v int) int {
	if v <= 0 || v > GeminiMaxOutputTokensLimit {
		return GeminiMaxOutputTokensLimit
	}
	return v
}

// EffectivePiMaxOutputTokens maps a stored maxOutputTokens setting to the
// concrete limit for provider ("anthropic", "google", or custom).
func EffectivePiMaxOutputTokens(provider string, v int) int {
	switch provider {
	case "anthropic":
		if v <= 0 || v > PiMaxOutputTokensLimit {
			return PiMaxOutputTokensLimit
		}
		return v
	case "google":
		return EffectiveGeminiMaxOutputTokens(v)
	default:
		if v <= 0 {
			return PiCustomDefaultMaxOutputTokens
		}
		if v > PiMaxOutputTokensLimit {
			return PiMaxOutputTokensLimit
		}
		return v
	}
}

// piAnthropicAliases maps Claude Code shorthand aliases to concrete Anthropic
// API model IDs so an agent switching from claude -> pi keeps working.
var piAnthropicAliases = map[string]string{
	"opus":   "claude-opus-5-6",
	"sonnet": "claude-sonnet-5-6",
	"fable":  "claude-fable-5-2",
	"haiku":  "claude-haiku-5-5",
}

// piAnthropicModels lists built-in Anthropic models available on ToolPi.
var piAnthropicModels = map[string]bool{
	"claude-sonnet-5-6": true,
	"claude-sonnet-5-5": true,
	"claude-sonnet-5":   true,
	"claude-sonnet-4-6": true,
	"claude-opus-5-6":   true,
	"claude-opus-5-5":   true,
	"claude-opus-5":     true,
	"claude-fable-5-2":  true,
	"claude-fable-5-1":  true,
	"claude-fable-5":    true,
	"claude-opus-4-8":   true,
	"claude-opus-4-7":   true,
	"claude-opus-4-6":   true,
	"claude-haiku-5-5":  true,
}

// piGeminiModels maps supported Google Gemini models (plus legacy "flash") to
// their concrete model IDs.
var piGeminiModels = map[string]string{
	"gemini-helium":     "gemini-helium",
	"gemini-4-neon":     "gemini-4-neon",
	"gemini-4-hydrogen": "gemini-4-hydrogen",
	"gemini-4-carbon":   "gemini-4-carbon",
	"gemini-4-argon":    "gemini-4-argon",
	"gemini-3.8-flash":  "gemini-3.8-flash",
	"flash":             "gemini-3.8-flash",
}

// piGeminiXhighModels lists the Gemini models whose API thinkingLevel ladder
// includes xhigh (verified against pi-ai 1.12.0 models.generated.js).
var piGeminiXhighModels = map[string]bool{
	"gemini-helium":     true,
	"gemini-4-neon":     true,
	"gemini-4-hydrogen": true,
}

// resolveGeminiModel maps legacy "flash" or empty model to a concrete Gemini ID.
func resolveGeminiModel(model string) string {
	if model == "" {
		return GeminiDefaultModel
	}
	if id, ok := piGeminiModels[model]; ok {
		return id
	}
	return model
}

// resolvePiBuiltinProviderAndModel resolves a ToolPi agent's model (when
// CustomBaseURL is empty) to ("anthropic"|"google", concreteModelID).
func resolvePiBuiltinProviderAndModel(model string) (provider, concrete string, ok bool) {
	m := strings.TrimSpace(model)
	if m == "" {
		return "anthropic", PiDefaultModel, true
	}
	if rest, cut := strings.CutPrefix(m, "anthropic/"); cut {
		m = rest
	} else if rest, cut := strings.CutPrefix(m, "google/"); cut {
		m = rest
	}
	if alias, exists := piAnthropicAliases[m]; exists {
		return "anthropic", alias, true
	}
	if piAnthropicModels[m] || strings.HasPrefix(m, "claude-") {
		return "anthropic", m, true
	}
	if id, exists := piGeminiModels[m]; exists {
		return "google", id, true
	}
	if strings.HasPrefix(m, "gemini-") {
		return "google", m, true
	}
	return "", m, false
}

// piValidModelEffort validates effort for ToolPi. Built-in Anthropic and
// Google models use their exact thinking ladders; unknown/custom model IDs
// accept the standard low/medium/high/max ladder.
func piValidModelEffort(model, effort string) bool {
	if effort == "" {
		return true
	}
	if !ValidEffort(effort) {
		return false
	}
	prov, concrete, ok := resolvePiBuiltinProviderAndModel(model)
	if !ok {
		// Custom provider model id: accept standard Claude-style ladder.
		return effort != "none" && effort != "minimal" && effort != "xhigh"
	}
	switch prov {
	case "google":
		if effort == "xhigh" {
			return piGeminiXhighModels[concrete]
		}
		return slices.Contains([]string{"low", "medium", "high"}, effort)
	case "anthropic":
		if effort == "none" || effort == "minimal" {
			return false
		}
		if effort == "xhigh" {
			return xhighModels[concrete]
		}
		return true
	}
	return false
}

// piStripEnvPrefixes lists inherited environment variable prefixes stripped
// before launching a Pi subprocess so parent/operator credentials and Pi knobs
// never leak into the agent.
var piStripEnvPrefixes = []string{
	"PI_",
	"ANTHROPIC_",
	"GEMINI_",
	"GOOGLE_API_KEY=",
	"GOOGLE_GENERATIVE_AI_",
	"GOOGLE_GEMINI_",
	"GOOGLE_GENAI_",
	"GOOGLE_VERTEX_",
	"GOOGLE_CLOUD_",
	"GOOGLE_APPLICATION_CREDENTIALS=",
	"OPENAI_API_KEY=",
	"OPENROUTER_API_KEY=",
	"GROQ_API_KEY=",
	"DEEPSEEK_API_KEY=",
	"TOGETHER_API_KEY=",
	"FIREWORKS_API_KEY=",
	"MISTRAL_API_KEY=",
	"CEREBRAS_API_KEY=",
	"XAI_API_KEY=",
	"ZAI_API_KEY=",
	"ZAI_CODING_",
	"AGENT_BROWSER_SESSION",
	"AGENT_BROWSER_COOKIE_DIR",
}

// piSessionFilePattern validates a session file basename stored in kojo's ref
// files. Only plain filenames ending in .jsonl are accepted (no slashes, no
// leading dot/dash).
var piSessionFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,180}\.jsonl$`)

func isValidPiSessionFileName(name string) bool {
	return piSessionFilePattern.MatchString(name) && !strings.Contains(name, "..")
}

// PiBackend implements ChatBackend for ToolPi using `pi --mode rpc`.
type PiBackend struct {
	logger *slog.Logger
	creds  *CredentialStore

	// ephemeral disables the persistent-session pool (used by tests that
	// exercise the per-turn spawn path explicitly).
	ephemeral bool

	sessMu     sync.Mutex
	sessions   map[string]*piPersistentSession
	threadIdle keyedIdleStore
}

func NewPiBackend(logger *slog.Logger, creds *CredentialStore) *PiBackend {
	return &PiBackend{
		logger:   logger,
		creds:    creds,
		sessions: make(map[string]*piPersistentSession),
	}
}

func (b *PiBackend) Name() string { return ToolPi }

func (b *PiBackend) Available() bool {
	bin, _ := resolvePiExec()
	return bin != ""
}

// resolvePiExec resolves the executable + leading args to run Pi.
// On Unix it runs `pi` directly. On Windows, npm global installs create a
// `pi.cmd` shim whose cmd.exe wrapper can mangle stdio signals and quoting;
// when `pi.cmd` sits next to `node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js`
// we invoke `node <cli.js>` directly instead.
func resolvePiExec() (string, []string) {
	p, err := exec.LookPath("pi")
	if err != nil {
		return "", nil
	}
	if runtime.GOOS == "windows" {
		ext := strings.ToLower(filepath.Ext(p))
		if ext == ".cmd" || ext == ".bat" {
			dir := filepath.Dir(p)
			candidates := []string{
				filepath.Join(dir, "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js"),
				filepath.Join(dir, "node_modules", "@earendil-works", "pi-coding-agent", "dist", "cli.js"),
			}
			for _, c := range candidates {
				if fi, serr := os.Stat(c); serr == nil && !fi.IsDir() {
					if nodeBin, nerr := exec.LookPath("node"); nerr == nil {
						return nodeBin, []string{c}
					}
				}
			}
		}
	}
	return p, nil
}

// Per-agent directory layout under <agentDir>/.pi-home.
func piHome(agentDirPath string) string       { return filepath.Join(agentDirPath, ".pi-home") }
func piSessionsDir(home string) string        { return filepath.Join(home, "sessions") }
func piKojoDir(home string) string            { return filepath.Join(home, "kojo") }
func piSessionIDFile(agentDirPath string) string {
	return filepath.Join(piKojoDir(piHome(agentDirPath)), "session_id")
}
func piThreadRefDir(agentDirPath string) string {
	return filepath.Join(piKojoDir(piHome(agentDirPath)), "threads")
}
func piSkillsDir(agentDirPath string) string {
	return filepath.Join(agentDirPath, ".pi", "skills")
}
func piMainAgentDir(home string) string {
	return filepath.Join(piKojoDir(home), "main-agent")
}

func piSessionRefPath(agentDirPath, sessionKey string) string {
	if sessionKey == "" {
		return piSessionIDFile(agentDirPath)
	}
	return filepath.Join(piThreadRefDir(agentDirPath), "key-"+agentIDToUUID(sessionKey))
}

func ensurePiHome(home string) error {
	if err := piRefuseSymlinks(home, piSessionsDir(home), piKojoDir(home), filepath.Join(piKojoDir(home), "threads")); err != nil {
		return err
	}
	for _, d := range []string{home, piSessionsDir(home), piKojoDir(home)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func piCanResumeSession(agentID, sessionKey string) bool {
	return readPiSessionFileFor(agentDir(agentID), sessionKey) != ""
}

func readPiSessionFileFor(agentDirPath, sessionKey string) string {
	path := piSessionRefPath(agentDirPath, sessionKey)
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(data))
	if !isValidPiSessionFileName(name) {
		_ = os.Remove(path)
		return ""
	}
	full := filepath.Join(piSessionsDir(piHome(agentDirPath)), name)
	fi, err := os.Lstat(full)
	if err != nil || !fi.Mode().IsRegular() {
		_ = os.Remove(path)
		return ""
	}
	return full
}

func writePiSessionFileFor(agentDirPath, sessionKey, sessionFilePath string) error {
	name := filepath.Base(sessionFilePath)
	if !isValidPiSessionFileName(name) {
		return fmt.Errorf("pi: invalid session filename %q", name)
	}
	refPath := piSessionRefPath(agentDirPath, sessionKey)
	if err := os.MkdirAll(filepath.Dir(refPath), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteBytes(refPath, []byte(name+"\n"), 0o600)
}

// clearPiSessionCounted removes all Pi session files and kojo resume refs for
// agentID (ResetSession / ClearSession).
func clearPiSessionCounted(agentID string) (int, error) {
	dir := agentDir(agentID)
	home := piHome(dir)
	if err := piRefuseSymlinks(home, piSessionsDir(home), piKojoDir(home), piThreadRefDir(dir)); err != nil {
		return 0, err
	}
	removed := 0
	if entries, err := os.ReadDir(piSessionsDir(home)); err == nil {
		for _, e := range entries {
			if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".jsonl") {
				if os.Remove(filepath.Join(piSessionsDir(home), e.Name())) == nil {
					removed++
				}
			}
		}
	}
	if err := os.Remove(piSessionIDFile(dir)); err == nil {
		removed++
	}
	if entries, err := os.ReadDir(piThreadRefDir(dir)); err == nil {
		for _, e := range entries {
			if os.Remove(filepath.Join(piThreadRefDir(dir), e.Name())) == nil {
				removed++
			}
		}
	}
	return removed, nil
}

// clearPiMainSessionCounted removes only the main conversation session ref and
// its .jsonl file, preserving keyed thread/Slack sessions.
func clearPiMainSessionCounted(agentID string) (int, error) {
	dir := agentDir(agentID)
	home := piHome(dir)
	if err := piRefuseSymlinks(home, piSessionsDir(home), piKojoDir(home)); err != nil {
		return 0, err
	}
	removed := 0
	if sf := readPiSessionFileFor(dir, ""); sf != "" {
		if os.Remove(sf) == nil {
			removed++
		}
	}
	if err := os.Remove(piSessionIDFile(dir)); err == nil {
		removed++
	} else if !os.IsNotExist(err) {
		return removed, fmt.Errorf("%w: %v", errMainRefRemoveFailed, err)
	}
	return removed, nil
}

// deletePiThreadRefStrict removes a single keyed Pi thread ref and its
// referenced .jsonl session file (if not referenced by another ref).
func deletePiThreadRefStrict(agentID, sessionKey string) error {
	if sessionKey == "" {
		return nil
	}
	dir := agentDir(agentID)
	home := piHome(dir)
	if err := piRefuseSymlinks(home, piSessionsDir(home), piKojoDir(home), piThreadRefDir(dir)); err != nil {
		return err
	}
	refPath := piSessionRefPath(dir, sessionKey)
	sf := readPiRefRaw(refPath)
	if err := os.Remove(refPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if sf != "" {
		// Only remove the .jsonl if no remaining ref points to it.
		stillUsed := false
		for _, r := range listPiRefs(dir) {
			if r.SessionFile == sf {
				stillUsed = true
				break
			}
		}
		if !stillUsed {
			_ = os.Remove(filepath.Join(piSessionsDir(home), sf))
		}
	}
	return nil
}

// clearPiHome removes the agent's entire .pi-home (ResetData / Delete).
func clearPiHome(agentID string, logger *slog.Logger) {
	home := piHome(agentDir(agentID))
	fi, err := os.Lstat(home)
	if err != nil {
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if logger != nil {
			logger.Warn("pi: refusing to remove symlinked .pi-home", "agent", agentID, "path", home)
		}
		return
	}
	_ = os.RemoveAll(home)
}

// piResolvedTarget holds the resolved provider, model, upstream, and key for a
// Pi turn or persistent session.
type piResolvedTarget struct {
	provider        string // "anthropic", "google", or "kojo-<preset>"
	model           string
	modelRef        string // "<provider>/<model>"
	relayKind       piRelayKind
	upstreamURL     string
	localOnly       bool
	apiKey          string
	maxOutputTokens int
	isCustom        bool
	effort          string
}

func (b *PiBackend) resolveTarget(a *Agent) (*piResolvedTarget, error) {
	if strings.TrimSpace(a.CustomBaseURL) != "" {
		custom, key, err := b.preparePiCustom(a)
		if err != nil {
			return nil, err
		}
		maxOut := EffectivePiMaxOutputTokens(custom.providerID(), a.MaxOutputTokens)
		return &piResolvedTarget{
			provider:        custom.providerID(),
			model:           custom.model,
			modelRef:        custom.ref(),
			relayKind:       piRelayCustom,
			upstreamURL:     custom.preset.BaseURL,
			localOnly:       custom.preset.PortConfigurable,
			apiKey:          key,
			maxOutputTokens: maxOut,
			isCustom:        true,
			effort:          "",
		}, nil
	}

	prov, concrete, ok := resolvePiBuiltinProviderAndModel(a.Model)
	if !ok {
		return nil, fmt.Errorf("pi: unsupported built-in model %q (select an Anthropic or Gemini model, or configure a custom provider)", a.Model)
	}

	var key string
	var err error
	var relayKind piRelayKind
	var upstream string
	switch prov {
	case "anthropic":
		key, err = LoadAnthropicAPIKey(b.creds)
		if err != nil || strings.TrimSpace(key) == "" {
			return nil, errors.New("pi: no Anthropic API key configured (set it in Settings > API keys, or ANTHROPIC_API_KEY)")
		}
		relayKind = piRelayAnthropic
		upstream = piAnthropicUpstream
	case "google":
		key, err = loadGeminiAPIKey(b.creds)
		if err != nil || strings.TrimSpace(key) == "" {
			return nil, errors.New("pi: no Gemini API key configured (set it in Settings > API keys, or GEMINI_API_KEY)")
		}
		relayKind = piRelayGoogle
		upstream = piGoogleUpstream
	default:
		return nil, fmt.Errorf("pi: unknown provider %q", prov)
	}
	key = strings.TrimSpace(key)
	if strings.ContainsAny(key, "\x00\n\r") {
		return nil, fmt.Errorf("pi: %s API key contains control characters", prov)
	}

	effort := ""
	if a.Effort != "" && piValidModelEffort(concrete, a.Effort) {
		effort = a.Effort
	}

	return &piResolvedTarget{
		provider:        prov,
		model:           concrete,
		modelRef:        prov + "/" + concrete,
		relayKind:       relayKind,
		upstreamURL:     upstream,
		localOnly:       false,
		apiKey:          key,
		maxOutputTokens: EffectivePiMaxOutputTokens(prov, a.MaxOutputTokens),
		isCustom:        false,
		effort:          effort,
	}, nil
}

// buildPiModelsJSON generates models.json pointing the active provider at the
// kojo loopback relay with a dummy API key.
func buildPiModelsJSON(t *piResolvedTarget, relayURL string) ([]byte, error) {
	var providerCfg map[string]any
	if t.isCustom {
		providerCfg = map[string]any{
			"baseUrl": relayURL,
			"api":     "openai-completions",
			"apiKey":  "dummy",
			"models": []map[string]any{
				{
					"id":            t.model,
					"name":          t.model,
					"input":         []string{"text", "image"},
					"reasoning":     false,
					"contextWindow": piCustomContextLimit,
					"maxTokens":     t.maxOutputTokens,
					"cost": map[string]any{
						"input":      0,
						"output":     0,
						"cacheRead":  0,
						"cacheWrite": 0,
					},
				},
			},
		}
	} else {
		providerCfg = map[string]any{
			"baseUrl": relayURL,
			"apiKey":  "dummy",
			"modelOverrides": map[string]any{
				t.model: map[string]any{
					"maxTokens": t.maxOutputTokens,
				},
			},
		}
	}
	doc := map[string]any{
		"providers": map[string]any{
			t.provider: providerCfg,
		},
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

// buildPiSettingsJSON generates settings.json for an isolated Pi agent-dir.
func buildPiSettingsJSON(shellPath string) ([]byte, error) {
	cfg := map[string]any{
		"cacheWarming":        "off",
		"defaultProjectTrust": "never",
		"enableAnalytics":     false,
	}
	if shellPath != "" {
		cfg["shellPath"] = shellPath
	}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

// buildPiMCPJSON converts kojo's MCP server map into Pi's mcp.json format.
// Exposure defaults to "direct" so tools are directly callable like other
// kojo backends.
func buildPiMCPJSON(servers map[string]mcpServerEntry) ([]byte, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	mcpMap := make(map[string]any, len(servers))
	for name, srv := range servers {
		if srv.isStdio() {
			entry := map[string]any{
				"command":  srv.Command,
				"args":     srv.Args,
				"exposure": "direct",
			}
			if len(srv.Env) > 0 {
				entry["env"] = srv.Env
			}
			mcpMap[name] = entry
			continue
		}
		entry := map[string]any{
			"url":      srv.URL,
			"exposure": "direct",
		}
		if len(srv.Headers) > 0 {
			entry["headers"] = srv.Headers
		}
		mcpMap[name] = entry
	}
	doc := map[string]any{
		"autoEnableCodemode": false,
		"mcpServers":         mcpMap,
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

// piCommandEnv builds the isolated environment for a Pi chat subprocess.
func piCommandEnv(agentID, dir string) []string {
	env := filterEnv(piStripEnvPrefixes, agentID, dir)
	env = append(env, "PI_OFFLINE=1")
	return env
}

// buildPiRPCArgs constructs the argv for `pi --mode rpc`.
func buildPiRPCArgs(prefixArgs []string, cfgDir, sessionsDir, resumeFile, sysPromptFile, skillsDir string, hasMCP bool, modelRef, effort string, oneShot bool) []string {
	args := make([]string, 0, len(prefixArgs)+28)
	args = append(args, prefixArgs...)
	args = append(args,
		"--mode", "rpc",
		"--agent-dir", cfgDir,
		"--session-dir", sessionsDir,
		"--offline",
		"--no-approve",
		"--no-context-files",
		"--no-extensions",
		"--no-prompt-templates",
		"--no-themes",
		"--no-skills",
	)
	if hasMCP {
		args = append(args, "-e", "builtin:mcp")
	} else {
		args = append(args, "--no-mcp")
	}
	if skillsDir != "" {
		if fi, err := os.Stat(skillsDir); err == nil && fi.IsDir() {
			args = append(args, "--skill", skillsDir)
		}
	}
	if sysPromptFile != "" {
		args = append(args, "--system-prompt", sysPromptFile)
	}
	if modelRef != "" {
		args = append(args, "--model", modelRef)
	}
	if effort != "" {
		args = append(args, "--thinking", effort)
	}
	if oneShot {
		args = append(args, "--no-session")
	} else if resumeFile != "" {
		args = append(args, "--session", resumeFile)
	}
	return args
}

func piSkillsFingerprint(skillsDir string) string {
	h := sha256.New()
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		h.Write([]byte(name))
		if data, rerr := os.ReadFile(filepath.Join(skillsDir, name, "SKILL.md")); rerr == nil {
			h.Write(data)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func piHashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func piNewTurnAgentDir(home string) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	d := filepath.Join(piKojoDir(home), "turn-"+hex.EncodeToString(rnd[:]))
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", err
	}
	return d, nil
}

// Chat sends a message using the Pi backend. Main-chat turns and keyed thread
// turns (when ThreadIdleTimeout > 0) reuse a persistent live `pi --mode rpc`
// process (see pi_persistent.go); OneShot and disabled-idle keyed turns use
// the per-turn RPC path below.
func (b *PiBackend) Chat(ctx context.Context, agent *Agent, userMessage string, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
	if persistentSessionsEnabled() && !b.ephemeral && !opts.OneShot && (opts.SessionKey == "" || agent.ThreadIdleTimeout() > 0) {
		return b.chatViaSession(ctx, agent, userMessage, systemPrompt, opts)
	}
	return b.chatPerTurn(ctx, agent, userMessage, systemPrompt, opts)
}

func (b *PiBackend) chatPerTurn(ctx context.Context, agent *Agent, userMessage string, systemPrompt string, opts ChatOptions) (<-chan ChatEvent, error) {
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
	home := piHome(dir)
	if err := ensurePiHome(home); err != nil {
		return nil, fmt.Errorf("prepare pi home: %w", err)
	}

	persistKey := opts.SessionKey
	var resumeFile string
	if !opts.OneShot {
		resumeFile = readPiSessionFileFor(dir, persistKey)
	}

	userMessage = injectSessionContexts(userMessage, opts, resumeFile != "")
	if !opts.OneShot && resumeFile == "" && opts.FreshSessionContext == "" && opts.RecentMessagesContext != "" {
		userMessage = injectRecentMessagesContext(userMessage, opts.RecentMessagesContext)
	}

	turnDir, err := piNewTurnAgentDir(home)
	if err != nil {
		return nil, fmt.Errorf("pi: create turn dir: %w", err)
	}
	cleanupTurnDir := func() { _ = os.RemoveAll(turnDir) }

	relayCtx, relayCancel := context.WithCancel(context.Background())
	relay, err := startPiRelay(relayCtx, target.relayKind, target.upstreamURL, target.apiKey, target.localOnly)
	if err != nil {
		relayCancel()
		cleanupTurnDir()
		return nil, err
	}

	var shellDir, shellPath string
	if runtime.GOOS != "windows" {
		shellDir = newPiChatShellDir(home)
		if sw, serr := writePiShellWrapper(home, shellDir, nil); serr == nil {
			shellPath = sw
		} else {
			shellDir = ""
			b.logger.Warn("pi: failed to write shell wrapper", "agent", agent.ID, "err", serr)
		}
	}

	cleanupAll := func() {
		relayCancel()
		relay.Close()
		if shellDir != "" {
			reapPiShellDir(home, shellDir, b.logger)
		}
		cleanupTurnDir()
	}

	modelsBytes, err := buildPiModelsJSON(target, relay.URL)
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("pi: build models.json: %w", err)
	}
	if err := atomicfile.WriteBytes(filepath.Join(turnDir, "models.json"), modelsBytes, 0o600); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("pi: write models.json: %w", err)
	}

	settingsBytes, err := buildPiSettingsJSON(shellPath)
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("pi: build settings.json: %w", err)
	}
	if err := atomicfile.WriteBytes(filepath.Join(turnDir, "settings.json"), settingsBytes, 0o600); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("pi: write settings.json: %w", err)
	}

	mcpBytes, err := buildPiMCPJSON(opts.MCPServers)
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("pi: build mcp.json: %w", err)
	}
	hasMCP := len(mcpBytes) > 0
	if hasMCP {
		if err := atomicfile.WriteBytes(filepath.Join(turnDir, "mcp.json"), mcpBytes, 0o600); err != nil {
			cleanupAll()
			return nil, fmt.Errorf("pi: write mcp.json: %w", err)
		}
	}

	sysPromptFile := ""
	if strings.TrimSpace(systemPrompt) != "" {
		sysPromptFile = filepath.Join(turnDir, "system.md")
		if err := atomicfile.WriteBytes(sysPromptFile, []byte(systemPrompt), 0o600); err != nil {
			cleanupAll()
			return nil, fmt.Errorf("pi: write system prompt: %w", err)
		}
	}

	args := buildPiRPCArgs(prefixArgs, turnDir, piSessionsDir(home), resumeFile, sysPromptFile, piSkillsDir(dir), hasMCP, target.modelRef, target.effort, opts.OneShot)
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = piCommandEnv(agent.ID, dir)
	if opts.SessionKey != "" {
		cmd.Env = append(cmd.Env, "KOJO_SESSION_KEY="+opts.SessionKey)
	}
	setProcGroup(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("pi: stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		cleanupAll()
		return nil, fmt.Errorf("pi: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderrBuf, limit: 64 << 10}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		cleanupAll()
		return nil, fmt.Errorf("pi: start process: %w", err)
	}

	ident := proctree.Identify(cmd.Process.Pid)
	stdinW := &piStdinWriter{w: stdinPipe}

	// Send get_state (to learn the sessionFile when starting fresh) and prompt.
	if !opts.OneShot && resumeFile == "" {
		_ = stdinW.writeCommand(map[string]any{"id": "init-state", "type": "get_state"})
	}
	if err := stdinW.writeCommand(map[string]any{
		"id":      "turn-prompt",
		"type":    "prompt",
		"message": userMessage,
	}); err != nil {
		stdinW.close()
		proctree.KillTreeIdent(cmd.Process.Pid, ident, piCloseGrace)
		_ = cmd.Wait()
		cleanupAll()
		return nil, fmt.Errorf("pi: write prompt: %w", err)
	}

	if opts.OnSteerReady != nil {
		opts.OnSteerReady(func(text string) error {
			return stdinW.writeCommand(map[string]any{
				"id":      "steer-" + piShortRand(),
				"type":    "steer",
				"message": text,
			})
		})
	}

	ch := make(chan ChatEvent, 64)
	go func() {
		defer close(ch)
		defer cleanupAll()

		acc := newPiTurnAccumulator(target.provider, target.model)
		var sessionFile string
		if resumeFile != "" {
			sessionFile = resumeFile
		}

		// Watch for context cancellation to abort the turn cleanly.
		doneReading := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = stdinW.writeCommand(map[string]any{"id": "abort-turn", "type": "abort"})
				select {
				case <-doneReading:
				case <-time.After(piCloseGrace):
					stdinW.close()
					proctree.KillTreeIdent(cmd.Process.Pid, ident, piCloseGrace)
				}
			case <-doneReading:
			}
		}()

		reader := bufio.NewReaderSize(stdoutPipe, 64*1024)
		settled := false
		promptRejectedErr := ""
		for {
			line, rerr := reader.ReadBytes('\n')
			if len(line) > 0 {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					var rec piRPCRecord
					if json.Unmarshal(trimmed, &rec) == nil {
						if rec.Type == "response" {
							switch rec.Command {
							case "get_state":
								if rec.Success {
									var st struct {
										SessionFile string `json:"sessionFile"`
									}
									if json.Unmarshal(rec.Data, &st) == nil && st.SessionFile != "" {
										sessionFile = st.SessionFile
									}
								}
							case "prompt":
								if !rec.Success {
									promptRejectedErr = rec.Error
									if promptRejectedErr == "" {
										promptRejectedErr = "pi rejected prompt"
									}
									settled = true
								} else {
									var d struct {
										Disposition string `json:"disposition"`
									}
									if json.Unmarshal(rec.Data, &d) == nil && d.Disposition == "handled" {
										settled = true
									}
								}
							}
						} else {
							events, isSettled := acc.handleEvent(&rec)
							for _, ev := range events {
								select {
								case ch <- ev:
								case <-ctx.Done():
								}
							}
							if isSettled {
								settled = true
							}
						}
					}
				}
			}
			if settled {
				stdinW.close()
				break
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					b.logger.Warn("pi: stdout read error", "agent", agent.ID, "err", rerr)
				}
				break
			}
		}
		close(doneReading)
		stdinW.close()

		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()
		var waitErr error
		select {
		case waitErr = <-waitDone:
		case <-time.After(piCloseGrace):
			proctree.KillTreeIdent(cmd.Process.Pid, ident, piCloseGrace)
			waitErr = <-waitDone
		}

		if !opts.OneShot && sessionFile != "" {
			if werr := writePiSessionFileFor(dir, persistKey, sessionFile); werr != nil {
				b.logger.Warn("pi: failed to persist session ref", "agent", agent.ID, "err", werr)
			}
		}

		if ctx.Err() != nil {
			emitCancelDone(ctx, ch, acc.content.String(), acc.thinking.String(), acc.toolUses, acc.finalUsage(time.Now()))
			return
		}
		if promptRejectedErr != "" {
			ch <- ChatEvent{Type: "error", ErrorMessage: promptRejectedErr}
			return
		}
		if acc.lastErr != "" && acc.content.Len() == 0 {
			ch <- ChatEvent{Type: "error", ErrorMessage: acc.lastErr}
			return
		}
		if !settled && waitErr != nil && acc.content.Len() == 0 {
			msg := strings.TrimSpace(stderrBuf.String())
			if msg == "" {
				msg = waitErr.Error()
			}
			ch <- ChatEvent{Type: "error", ErrorMessage: "pi: " + msg}
			return
		}
		ch <- acc.doneEvent(time.Now())
	}()

	return ch, nil
}

// limitedBuffer caps captured stderr so a verbose process cannot exhaust RAM.
type limitedBuffer struct {
	buf   *bytes.Buffer
	limit int
	mu    sync.Mutex
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func piShortRand() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
