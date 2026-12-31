package session

import (
	"regexp"
	"strings"
)

// toolPi is the PTY tool that runs API-key backed models (Anthropic, Google
// Gemini) in the Pi TUI (`pi`, @earendil-works/pi-coding-agent).
// Legacy "gemini" and "gemini-api" sessions normalize to toolPi.
//
// Unlike claude / grok, pi is never exec'd directly: it would read the
// operator's ~/.pi/agent and ambient env keys. A ToolLauncher wired by the
// server isolates every launch (kojo-managed Pi home, API key via one-shot
// FIFO, shell wrapper that strips keys and logs process groups).
const toolPi = "pi"

// toolGeminiAgy is the PTY tool that runs the Antigravity CLI (`agy`, the
// successor of Google's gemini-cli) as the operator.
const toolGeminiAgy = "gemini-agy"

// toolBinary maps a tool id to the executable it runs.
func toolBinary(tool string) string {
	switch tool {
	case toolPi:
		return "pi"
	case toolGeminiAgy:
		return "agy"
	}
	return tool
}

// ToolLaunchRequest describes one PTY launch handed to a ToolLauncher.
type ToolLaunchRequest struct {
	ToolPath string
	WorkDir  string
	Args     []string
}

// ToolLaunch is a ToolLauncher's answer: the executable the tmux shell runs
// in place of the CLI binary, and its args.
type ToolLaunch struct {
	Path    string
	Args    []string
	Cleanup func()
}

// ToolLauncher prepares an isolated launch for a user tool.
type ToolLauncher func(ToolLaunchRequest) (ToolLaunch, error)

// SetToolLauncher installs the launcher for a user tool. A nil fn removes it.
func (m *Manager) SetToolLauncher(tool string, fn ToolLauncher) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.launchers == nil {
		m.launchers = make(map[string]ToolLauncher)
	}
	if fn == nil {
		delete(m.launchers, tool)
		return
	}
	m.launchers[tool] = fn
}

func (m *Manager) toolLauncher(tool string) ToolLauncher {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.launchers[tool]
}

// ToolReaper cleans up after a user tool's PTY run once the tool's process
// tree is down. For pi it kills orphaned background shell process groups.
type ToolReaper func(workDir, toolSessionID string)

// SetToolReaper installs the reaper for a user tool. A nil fn removes it.
func (m *Manager) SetToolReaper(tool string, fn ToolReaper) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reapers == nil {
		m.reapers = make(map[string]ToolReaper)
	}
	if fn == nil {
		delete(m.reapers, tool)
		return
	}
	m.reapers[tool] = fn
}

func (m *Manager) reapTool(s *Session) {
	s.mu.Lock()
	tool := NormalizeToolName(s.Tool)
	workDir := s.WorkDir
	toolSessionID := s.ToolSessionID
	s.mu.Unlock()
	m.mu.Lock()
	fn := m.reapers[tool]
	m.mu.Unlock()
	if fn != nil && toolSessionID != "" {
		fn(workDir, toolSessionID)
	}
}

func toolRequiresLauncher(tool string) bool { return tool == toolPi }

func piFlagMatch(a string, names ...string) (joined string, split, ok bool) {
	for _, n := range names {
		if a == n {
			return "", true, true
		}
		if v, found := strings.CutPrefix(a, n+"="); found {
			return v, false, true
		}
	}
	return "", false, false
}

var (
	piSessionFlags  = []string{"--session-id", "--session", "-s"}
	piContinueFlags = []string{"--continue", "-c"}
)

var piSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// assignPiSessionID returns any explicit --session-id pinned in args; when
// empty, the Pi launcher mints a deterministic ID and passes --session-id,
// captured by launchedPiSessionID.
func assignPiSessionID(args []string) (string, []string) {
	for i, a := range args {
		if v, split, ok := piFlagMatch(a, "--session-id"); ok {
			if split {
				v = ""
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					v = args[i+1]
				}
			}
			v = strings.TrimSpace(v)
			if piSessionIDPattern.MatchString(v) {
				return v, args
			}
		}
	}
	return "", args
}

// launchedPiSessionID extracts the --session-id chosen by the launcher.
func launchedPiSessionID(launchArgs []string) string {
	sid := ""
	for i := 0; i+1 < len(launchArgs); i++ {
		if launchArgs[i] == "--session-id" && piSessionIDPattern.MatchString(launchArgs[i+1]) {
			sid = launchArgs[i+1]
		}
	}
	return sid
}

// buildPiRestartArgs strips prior session-selection flags and pins
// --session-id <toolSessionID> when valid, else --continue.
func buildPiRestartArgs(origArgs []string, toolSessionID string) []string {
	args := make([]string, 0, len(origArgs)+2)
	for i := 0; i < len(origArgs); i++ {
		a := origArgs[i]
		if _, split, ok := piFlagMatch(a, piSessionFlags...); ok {
			if split && i+1 < len(origArgs) && !strings.HasPrefix(origArgs[i+1], "-") {
				i++
			}
			continue
		}
		if _, _, ok := piFlagMatch(a, piContinueFlags...); ok {
			continue
		}
		if a == "--fork" || strings.HasPrefix(a, "--fork=") {
			continue
		}
		args = append(args, a)
	}
	if piSessionIDPattern.MatchString(toolSessionID) {
		return append(args, "--session-id", toolSessionID)
	}
	return append(args, "--continue")
}

// buildAgyRestartArgs restarts a gemini-agy session. kojo does not record an
// agy conversation id for PTY sessions (agy creates it internally), so a
// restart asks agy to pick up the workspace's latest conversation with
// --continue.
func buildAgyRestartArgs(origArgs []string) []string {
	args := make([]string, 0, len(origArgs)+1)
	for i := 0; i < len(origArgs); i++ {
		a := origArgs[i]
		if _, split, ok := piFlagMatch(a, "--conversation", "--resume", "-r"); ok {
			if split && i+1 < len(origArgs) && !strings.HasPrefix(origArgs[i+1], "-") {
				i++
			}
			continue
		}
		if _, _, ok := piFlagMatch(a, "--continue", "-c"); ok {
			continue
		}
		args = append(args, a)
	}
	return append(args, "--continue")
}
