package agent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"

	"github.com/loppo-llc/kojo/internal/atomicfile"
)

// codexThreadIDPattern matches Codex app-server thread IDs. Current
// Codex builds use UUIDv7-shaped lowercase hex IDs; keeping the
// validation strict prevents poisoned .codex/threads refs from
// reaching thread/resume or filesystem joins.
var codexThreadIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func isCodexThreadID(s string) bool {
	return codexThreadIDPattern.MatchString(s)
}

type codexThreadRef struct {
	Goal        *GoalBinding `json:"goal,omitempty"`
	ThreadID    string       `json:"thread_id"`
	RolloutPath string       `json:"rollout_path,omitempty"`
	// ServiceTier is the service tier kojo explicitly requested for this
	// thread ("" = none, leaving the codex CLI default). Codex persists a
	// requested tier in the thread itself and re-applies it on every
	// thread/resume, so kojo must remember having set Fast to be able to
	// reset it when the agent's CodexFast flag is turned off.
	ServiceTier string `json:"service_tier,omitempty"`
}

// codexFastServiceTier is the app-server service tier id behind codex's
// "Fast" mode (model/list reports it as {"id":"priority","name":"Fast"}).
const codexFastServiceTier = "priority"

// codexServiceTierParam decides the serviceTier field for thread/start or
// thread/resume. fast requests the Fast tier. Otherwise a thread kojo
// previously put on Fast (prevTier) gets an explicit null, which makes
// codex drop back to the standard tier; any other thread gets no field at
// all so the CLI / ~/.codex/config.toml default stays in charge.
//
// The tier is applied when kojo starts or resumes a thread. A native goal
// already running in its own app-server keeps the tier it was resumed with
// until that runtime next resumes the thread (the same timing as effort,
// which goals receive via launch flags).
func codexServiceTierParam(fast bool, prevTier string) (value any, set bool) {
	if fast {
		return codexFastServiceTier, true
	}
	if prevTier == codexFastServiceTier {
		return nil, true
	}
	return nil, false
}

// sanitizeCodexServiceTier keeps only the tier value kojo itself records.
func sanitizeCodexServiceTier(tier string) string {
	if tier == codexFastServiceTier {
		return tier
	}
	return ""
}

// codexAppliedServiceTier is the ServiceTier to record for a thread after
// a successful thread/start or thread/resume.
func codexAppliedServiceTier(fast bool) string {
	if fast {
		return codexFastServiceTier
	}
	return ""
}

func codexThreadRefDir(agentID string) string {
	return filepath.Join(agentDir(agentID), ".codex", "threads")
}

func codexThreadRefName(sessionKey string) string {
	if sessionKey == "" {
		return "main.json"
	}
	return "key-" + agentIDToUUID(sessionKey) + ".json"
}

func codexThreadRefPath(agentID, sessionKey string) string {
	return filepath.Join(codexThreadRefDir(agentID), codexThreadRefName(sessionKey))
}

func readCodexThreadRef(agentID, sessionKey string) (*codexThreadRef, error) {
	body, err := os.ReadFile(codexThreadRefPath(agentID, sessionKey))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ref codexThreadRef
	if err := json.Unmarshal(body, &ref); err != nil {
		return nil, err
	}
	if !isCodexThreadID(ref.ThreadID) {
		_ = os.Remove(codexThreadRefPath(agentID, sessionKey))
		return nil, fmt.Errorf("invalid codex thread_id %q", ref.ThreadID)
	}
	if ref.Goal != nil {
		if err := os.Chmod(codexThreadRefPath(agentID, sessionKey), 0o600); err != nil {
			return nil, err
		}
	}
	return &ref, nil
}

func writeCodexThreadRef(agentID, sessionKey string, ref codexThreadRef, logger *slog.Logger) {
	unlock := goalRefLocks.Lock(codexThreadRefPath(agentID, sessionKey))
	defer unlock()
	if current, err := readCodexThreadRef(agentID, sessionKey); err == nil && current != nil && current.ThreadID == ref.ThreadID && current.Goal != nil {
		ref.Goal = current.Goal
	}

	if logger == nil {
		logger = slog.Default()
	}
	if !isCodexThreadID(ref.ThreadID) {
		logger.Warn("codex: refusing to persist invalid thread id", "agent", agentID, "thread_id", ref.ThreadID)
		return
	}
	dir := codexThreadRefDir(agentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logger.Warn("codex: mkdir thread ref dir failed", "agent", agentID, "err", err)
		return
	}
	body, err := json.MarshalIndent(ref, "", "  ")
	if err != nil {
		logger.Warn("codex: marshal thread ref failed", "agent", agentID, "err", err)
		return
	}
	if err := atomicfile.WriteBytes(codexThreadRefPath(agentID, sessionKey), append(body, '\n'), 0o600); err != nil {
		logger.Warn("codex: write thread ref failed", "agent", agentID, "err", err)
	}
}

func deleteCodexThreadRef(agentID, sessionKey string, logger *slog.Logger) {
	if err := deleteCodexThreadRefStrict(agentID, sessionKey); err != nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("codex: remove stale thread ref failed", "agent", agentID, "err", err)
	}
}

func deleteCodexThreadRefStrict(agentID, sessionKey string) error {
	err := os.Remove(codexThreadRefPath(agentID, sessionKey))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func cloneStringAnyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func waitCodexRPCResponse(scanner *jsonlLineScanner, id int64, respondServerRequest codexServerRequestResponder, logger *slog.Logger) (*rpcMessage, bool, error) {
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		handled, err := handleCodexServerRequest(&msg, respondServerRequest, logger)
		if err != nil {
			return nil, false, err
		}
		if handled {
			continue
		}
		if got, ok := msg.numericID(); ok && got == id {
			return &msg, true, nil
		}
	}
	return nil, false, nil
}

func decodeCodexThreadResult(raw *json.RawMessage) (threadID, rolloutPath string) {
	if raw == nil {
		return "", ""
	}
	var result struct {
		Thread struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(*raw, &result); err != nil {
		return "", ""
	}
	return result.Thread.ID, result.Thread.Path
}

func codexEffortForProtocol(model, effort string) string {
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return effort
	case "max":
		// Of the codex models kojo whitelists, only gpt-6.3-astra, the
		// gpt-6.2 family (sol, astra), the gpt-6.1 family (sol, terra),
		// the gpt-6 family (sol, astra, luna) and the gpt-5.6 family
		// advertise "max" (codex CLI 0.177.3).
		// ValidModelEffort rejects codex-model+max combos elsewhere, but
		// an agent with an EMPTY model (CLI-default) can hold effort=max
		// — dropping it here keeps the pre-gpt-5.6 behavior (CLI default
		// effort with a warn) instead of erroring the turn when the CLI
		// default resolves to an older model.
		if codexMaxEffortModels[model] {
			return effort
		}
		return ""
	default:
		return ""
	}
}

func codexCanResumeSession(agentID, sessionKey string) bool {
	if sessionKey == "" {
		return false
	}
	ref, err := readCodexThreadRef(agentID, sessionKey)
	if err != nil || ref == nil || ref.ThreadID == "" {
		return false
	}
	path := ref.RolloutPath
	if path == "" {
		path = lookupCodexRolloutPath(ref.ThreadID)
	}
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Size() > 0
}
