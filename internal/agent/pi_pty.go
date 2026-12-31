package agent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/atomicfile"
	"github.com/loppo-llc/kojo/internal/configdir"
)

// Interactive (PTY) Pi sessions run the Pi TUI (`pi`).
//
// A kojo PTY session runs inside tmux through the operator's login shell
// (`<shell> -lic '<cmd>'`) on the shared tmux server, so neither the process
// env nor argv can carry isolation or API keys safely. kojo therefore launches
// a one-shot wrapper script in place of the pi binary:
//   - The wrapper (0700, in a 0700 dir, no secrets inside) deletes itself,
//     unsets inherited provider/Pi/KOJO env vars, reads the real API key from
//     a one-shot FIFO served from kojo memory, exports it for Pi only, and
//     execs `pi` with --agent-dir / --session-dir / --offline / --no-approve /
//     --no-context-files / --no-extensions [-e builtin:mcp] / --no-skills /
//     --model / --thinking / --session-id.
//   - The shellPath wrapper (pi_shell.go) logs each bash-tool process group
//     for reaping AND unsets ANTHROPIC_API_KEY / GEMINI_API_KEY before exec'ing
//     the real shell so LLM-invoked bash commands do not see the key.
//
// Isolation matches the chat backend:
//   - A session whose workDir is inside an agent directory uses that agent's
//     Pi home (<agentDir>/.pi-home) and, for a ToolPi agent, its default model,
//     effort, maxOutputTokens, MCP servers, and skills.
//   - Any other session uses one kojo-managed home shared by plain sessions,
//     <configdir>/pi-home: never ~/.pi.

func piPlainHome() string {
	return filepath.Join(configdir.Path(), "pi-home")
}

func piPTYLaunchDir() string {
	return filepath.Join(piKojoDir(piPlainHome()), "pty-launch")
}

func piLegacyPTYLaunchDirs() []string {
	return []string{
		filepath.Join(configdir.Path(), "opencode-home", "kojo", "pty-launch"),
		filepath.Join(configdir.Path(), "gemini-cli-home", "kojo", "pty-launch"),
	}
}

const (
	piPTYWrapperMaxAge = 10 * time.Minute
	piPTYConfigMaxAge  = 30 * 24 * time.Hour
)

var piPTYSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

var piPTYEnvUnset = []string{
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"ANTHROPIC_OAUTH_TOKEN",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"GOOGLE_CLOUD_ACCESS_TOKEN",
	"GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_LOCATION",
	"GOOGLE_APPLICATION_CREDENTIALS",
	"OPENAI_API_KEY",
	"OPENROUTER_API_KEY",
	"AGENT_BROWSER_SESSION",
	"AGENT_BROWSER_COOKIE_DIR",
}

var piPTYEnvUnsetPatterns = []string{
	"PI_", "ANTHROPIC_", "GEMINI_", "GOOGLE_GENERATIVE_AI_", "GOOGLE_GEMINI_",
	"GOOGLE_GENAI_", "GOOGLE_VERTEX_", "OPENCODE", "KOJO_",
}

type piPTYTarget struct {
	home            string
	agentID         string
	model           string
	effort          string
	maxOutputTokens int
}

func (m *Manager) piPTYTargetFor(workDir string) piPTYTarget {
	plain := piPTYTarget{home: piPlainHome(), model: PiDefaultModel}
	real := resolvedAbs(workDir)
	root := resolvedAbs(agentsDir())
	if real == "" || root == "" {
		return plain
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return plain
	}
	id := strings.SplitN(rel, string(filepath.Separator), 2)[0]
	m.mu.Lock()
	a, ok := m.agents[id]
	var tool, model, effort string
	var maxOut int
	if ok {
		tool, model, effort, maxOut = a.Tool, a.Model, a.Effort, a.MaxOutputTokens
	}
	m.mu.Unlock()
	if !ok {
		return plain
	}
	t := piPTYTarget{home: piHome(agentDir(id)), agentID: id, model: PiDefaultModel}
	if NormalizeToolName(tool) == ToolPi && strings.TrimSpace(a.CustomBaseURL) == "" {
		if _, concrete, ok := resolvePiBuiltinProviderAndModel(model); ok {
			t.model = concrete
		}
		t.effort = effort
		t.maxOutputTokens = maxOut
	}
	return t
}

func resolvedAbs(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// piPTYArgs rewrites session args for the Pi TUI:
//   - --effort is rewritten to --thinking;
//   - --model / -m is resolved to <provider>/<concreteModel>;
//   - legacy OpenCode / gemini-cli flags (--auto, --approval-mode, -y, etc.) are dropped.
func piPTYArgs(args []string, defaultModel string) (out []string, provider, model, effort, sessionID string) {
	out = make([]string, 0, len(args)+4)
	args = piDropLegacyArgs(args)
	foundModel := false

	pinModel := func(v string) string {
		foundModel = true
		p, concrete, ok := resolvePiBuiltinProviderAndModel(v)
		if ok {
			provider = p
			model = concrete
			return p + "/" + concrete
		}
		model = strings.TrimSpace(v)
		return model
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--effort" || a == "--thinking":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				effort = strings.TrimSpace(args[i+1])
				i++
			}
			continue
		case strings.HasPrefix(a, "--effort="):
			effort = strings.TrimSpace(strings.TrimPrefix(a, "--effort="))
			continue
		case strings.HasPrefix(a, "--thinking="):
			effort = strings.TrimSpace(strings.TrimPrefix(a, "--thinking="))
			continue
		case a == "--model" || a == "-m":
			if i+1 < len(args) {
				out = append(out, "--model", pinModel(args[i+1]))
				i++
			}
			continue
		case strings.HasPrefix(a, "--model="):
			out = append(out, "--model", pinModel(strings.TrimPrefix(a, "--model=")))
			continue
		case strings.HasPrefix(a, "-m="):
			out = append(out, "--model", pinModel(strings.TrimPrefix(a, "-m=")))
			continue
		case a == "--session-id":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				sid := strings.TrimSpace(args[i+1])
				if piPTYSessionIDPattern.MatchString(sid) {
					sessionID = sid
				}
				i++
			}
			continue
		case strings.HasPrefix(a, "--session-id="):
			sid := strings.TrimSpace(strings.TrimPrefix(a, "--session-id="))
			if piPTYSessionIDPattern.MatchString(sid) {
				sessionID = sid
			}
			continue
		}
		out = append(out, a)
	}

	if !foundModel {
		p, concrete, ok := resolvePiBuiltinProviderAndModel(defaultModel)
		if !ok {
			p, concrete = "anthropic", PiDefaultModel
		}
		provider = p
		model = concrete
		out = append([]string{"--model", p + "/" + concrete}, out...)
	}
	return out, provider, model, effort, sessionID
}

var piLegacyValueFlags = []string{"--approval-mode", "--session-file", "-s"}
var piLegacyBoolFlags = []string{"--auto", "-y", "--yolo", "--dangerously-skip-permissions", "--skip-trust"}

func piDropLegacyArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if slices.Contains(piLegacyBoolFlags, a) {
			continue
		}
		dropped := false
		for _, f := range piLegacyValueFlags {
			if a == f {
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
				}
				dropped = true
				break
			}
			if strings.HasPrefix(a, f+"=") {
				dropped = true
				break
			}
		}
		if !dropped {
			out = append(out, a)
		}
	}
	return out
}

func newPiPTYSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "pty-" + hex.EncodeToString(b[:])
}

func piPTYLaunchSessionID(args []string) string {
	sid := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--session-id" && piPTYSessionIDPattern.MatchString(args[i+1]) {
			sid = args[i+1]
		}
	}
	return sid
}

// PiPTYLaunch prepares one interactive Pi TUI launch for a kojo PTY session.
func (m *Manager) PiPTYLaunch(piPath, workDir string, args []string) (string, []string, func(), error) {
	if runtime.GOOS == "windows" {
		return "", nil, nil, errors.New("pi PTY sessions are not supported on Windows")
	}

	t := m.piPTYTargetFor(workDir)
	if err := ensurePiHome(t.home); err != nil {
		return "", nil, nil, fmt.Errorf("prepare pi home: %w", err)
	}

	runArgs, provider, model, effort, sessionID := piPTYArgs(args, t.model)
	if effort == "" {
		effort = t.effort
	}
	if effort != "" && !piValidModelEffort(model, effort) {
		effort = ""
	}
	if sessionID == "" {
		sessionID = newPiPTYSessionID()
	}

	var keyEnv, apiKey string
	var err error
	switch provider {
	case "anthropic":
		keyEnv = "ANTHROPIC_API_KEY"
		apiKey, err = LoadAnthropicAPIKey(m.creds)
		if err != nil || strings.TrimSpace(apiKey) == "" {
			return "", nil, nil, errors.New("pi: no Anthropic API key configured (set it in Settings > API keys)")
		}
	case "google":
		keyEnv = "GEMINI_API_KEY"
		apiKey, err = loadGeminiAPIKey(m.creds)
		if err != nil || strings.TrimSpace(apiKey) == "" {
			return "", nil, nil, errors.New("pi: no Gemini API key configured (set it in Settings > API keys)")
		}
	default:
		return "", nil, nil, fmt.Errorf("pi PTY: unsupported provider %q for model %q", provider, model)
	}
	apiKey = strings.TrimSpace(apiKey)
	if strings.ContainsAny(apiKey, "\x00\n\r") {
		return "", nil, nil, fmt.Errorf("pi PTY: %s API key contains control characters", provider)
	}

	// Per-session agent-dir under <home>/kojo/pty-<hash> so concurrent PTYs
	// never collide on settings.json / models.json / mcp.json.
	var mcp map[string]mcpServerEntry
	skillsDir := ""
	if t.agentID != "" {
		apiBase := ""
		if m.groupdms != nil {
			apiBase = m.groupdms.APIBase()
		}
		mcp = BuildMCPServers(t.agentID, apiBase)
		skillsDir = piSkillsDir(agentDir(t.agentID))
	}

	shellDir := piPTYShellDir(t.home, sessionID)
	shellPath, serr := writePiShellWrapper(t.home, shellDir, []string{"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"})
	if serr != nil && m.logger != nil {
		m.logger.Warn("pi PTY: failed to write shell wrapper", "err", serr)
	}

	maxOut := EffectivePiMaxOutputTokens(provider, t.maxOutputTokens)
	modelsDoc := map[string]any{
		"providers": map[string]any{
			provider: map[string]any{
				"modelOverrides": map[string]any{
					model: map[string]any{"maxTokens": maxOut},
				},
			},
		},
	}
	modelsBytes, err := jsonMarshalPretty(modelsDoc)
	if err != nil {
		return "", nil, nil, err
	}
	settingsBytes, err := buildPiSettingsJSON(shellPath)
	if err != nil {
		return "", nil, nil, err
	}
	mcpBytes, err := buildPiMCPJSON(mcp)
	if err != nil {
		return "", nil, nil, err
	}

	cfgSum := sha256.Sum256(append(append(append([]byte{}, modelsBytes...), settingsBytes...), mcpBytes...))
	cfgDir := filepath.Join(piKojoDir(t.home), "pty-cfg-"+hex.EncodeToString(cfgSum[:8]))
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return "", nil, nil, err
	}
	if err := atomicfile.WriteBytes(filepath.Join(cfgDir, "models.json"), modelsBytes, 0o600); err != nil {
		return "", nil, nil, err
	}
	if err := atomicfile.WriteBytes(filepath.Join(cfgDir, "settings.json"), settingsBytes, 0o600); err != nil {
		return "", nil, nil, err
	}
	hasMCP := len(mcpBytes) > 0
	mcpPath := filepath.Join(cfgDir, "mcp.json")
	if hasMCP {
		if err := atomicfile.WriteBytes(mcpPath, mcpBytes, 0o600); err != nil {
			return "", nil, nil, err
		}
	} else {
		_ = os.Remove(mcpPath)
	}

	// Build final Pi TUI args.
	finalArgs := []string{
		"--agent-dir", cfgDir,
		"--session-dir", piSessionsDir(t.home),
		"--session-id", sessionID,
		"--offline",
		"--no-approve",
		"--no-context-files",
		"--no-extensions",
		"--no-prompt-templates",
		"--no-themes",
		"--no-skills",
	}
	if hasMCP {
		finalArgs = append(finalArgs, "-e", "builtin:mcp")
	} else {
		finalArgs = append(finalArgs, "--no-mcp")
	}
	if skillsDir != "" {
		if fi, err := os.Stat(skillsDir); err == nil && fi.IsDir() {
			finalArgs = append(finalArgs, "--skill", skillsDir)
		}
	}
	if effort != "" {
		finalArgs = append(finalArgs, "--thinking", effort)
	}
	finalArgs = append(finalArgs, runArgs...)

	// Prepare one-shot launch wrapper + FIFO for the API key.
	launchDir := piPTYLaunchDir()
	if err := os.MkdirAll(launchDir, 0o700); err != nil {
		return "", nil, nil, fmt.Errorf("create pi pty launch dir: %w", err)
	}
	_ = os.Chmod(launchDir, 0o700)
	sweepPiPTYLaunchDirs(time.Now())

	var rnd [12]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", nil, nil, err
	}
	tok := hex.EncodeToString(rnd[:])
	fifoPath := filepath.Join(launchDir, "key-"+tok+".fifo")
	wrapperPath := filepath.Join(launchDir, "launch-"+tok+".sh")

	if err := makeKeyFIFO(fifoPath); err != nil {
		return "", nil, nil, fmt.Errorf("create key fifo: %w", err)
	}
	stopFIFO := serveKeyFIFO(fifoPath, apiKey, piPTYWrapperMaxAge, m.logger)

	wrapperBody := buildPiPTYWrapper(piPath, fifoPath, keyEnv)
	if err := os.WriteFile(wrapperPath, []byte(wrapperBody), 0o700); err != nil {
		stopFIFO()
		_ = os.Remove(fifoPath)
		return "", nil, nil, fmt.Errorf("write pi pty wrapper: %w", err)
	}

	cleanup := func() {
		stopFIFO()
		_ = os.Remove(fifoPath)
		_ = os.Remove(wrapperPath)
	}
	return wrapperPath, finalArgs, cleanup, nil
}

func buildPiPTYWrapper(piPath, fifoPath, keyEnv string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("rm -f \"$0\" 2>/dev/null\n")
	for _, k := range piPTYEnvUnset {
		b.WriteString("unset " + k + "\n")
	}
	// Drop any matching prefixes inherited from tmux server / shell rc files.
	b.WriteString("for _k in $(env | cut -d= -f1); do\n")
	b.WriteString("  case \"$_k\" in\n")
	b.WriteString("    " + strings.Join(piPTYEnvUnsetPatterns, "*|") + "*) unset \"$_k\" ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("done\n")
	b.WriteString("unset _k\n")
	b.WriteString("IFS= read -r _kojo_key < " + shSingleQuote(fifoPath) + "\n")
	b.WriteString("rm -f " + shSingleQuote(fifoPath) + " 2>/dev/null\n")
	b.WriteString("export " + keyEnv + "=\"$_kojo_key\"\n")
	b.WriteString("unset _kojo_key\n")
	b.WriteString("export PI_OFFLINE=1\n")
	b.WriteString("exec " + shSingleQuote(piPath) + " \"$@\"\n")
	return b.String()
}

// PiPTYReap kills any orphaned background shell process groups created by a Pi
// PTY session and cleans up its wrapper dir.
func (m *Manager) PiPTYReap(workDir, toolSessionID string) {
	if runtime.GOOS == "windows" || !piPTYSessionIDPattern.MatchString(toolSessionID) {
		return
	}
	t := m.piPTYTargetFor(workDir)
	reapPiShellDir(t.home, piPTYShellDir(t.home, toolSessionID), m.logger)
}

func sweepPiPTYLaunchDirs(now time.Time) {
	cutoff := now.Add(-piPTYWrapperMaxAge)
	dirs := append([]string{piPTYLaunchDir()}, piLegacyPTYLaunchDirs()...)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

func jsonMarshalPretty(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
