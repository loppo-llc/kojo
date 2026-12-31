package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// keyedIdleEntry stores an agent's effective thread/keyed process idle timeout
// along with the Agent.UpdatedAt version it came from.
type keyedIdleEntry struct {
	d         time.Duration
	disabled  bool
	updatedAt string
}

// keyedIdleStore caches per-agent ThreadIdleTimeout overrides for persistent
// keyed session pools (Claude, Agy, Pi). The zero value is ready to use.
// Leaf lock: safe to call while holding a session mutex.
type keyedIdleStore struct {
	mu      sync.Mutex
	byAgent map[string]keyedIdleEntry
}

// get returns the agent's effective keyed-session idle timeout, or 0 when
// disabled (ThreadIdleMinutes == -1). Defaults to defaultThreadIdleTimeout
// when no entry has been recorded yet or ThreadIdleMinutes == 0.
func (st *keyedIdleStore) get(agentID string) time.Duration {
	st.mu.Lock()
	defer st.mu.Unlock()
	ent, ok := st.byAgent[agentID]
	if !ok {
		return defaultThreadIdleTimeout
	}
	if ent.disabled {
		return 0
	}
	if ent.d <= 0 {
		return defaultThreadIdleTimeout
	}
	return ent.d
}

// record stores the timeout from agent row a unless a newer row version was
// already recorded (mirrors recordKeyedLingerMax).
func (st *keyedIdleStore) record(a *Agent, fromUpdate bool) bool {
	if a == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if cur, ok := st.byAgent[a.ID]; ok {
		if cur.updatedAt > a.UpdatedAt || (!fromUpdate && cur.updatedAt == a.UpdatedAt) {
			return false
		}
	}
	if st.byAgent == nil {
		st.byAgent = make(map[string]keyedIdleEntry)
	}
	disabled := a.ThreadIdleMinutes < 0
	var d time.Duration
	if !disabled && a.ThreadIdleMinutes > 0 && ValidThreadIdle(a.ThreadIdleMinutes) {
		d = time.Duration(a.ThreadIdleMinutes) * time.Minute
	}
	st.byAgent[a.ID] = keyedIdleEntry{
		d:         d,
		disabled:  disabled,
		updatedAt: a.UpdatedAt,
	}
	return true
}

// fingerprintKeyedArgs hashes CLI arguments that affect process configuration
// (model, effort, MCP config, tool allowlists) while ignoring per-turn flags
// (--resume, --session-id, --system-prompt) whose values vary across turns
// (e.g. speaker/header hints). Used to detect config changes on idle keyed
// processes without forcing needless respawns.
func fingerprintKeyedArgs(args []string) string {
	h := sha256.New()
	skip := false
	for _, a := range args {
		if skip {
			skip = false
			continue
		}
		if a == "--resume" || a == "--session-id" || a == "--system-prompt" {
			skip = true
			continue
		}
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// closeKeyedSessionSync terminates any live keyed persistent process for
// (agentID, sessionKey) across every backend that pools keyed sessions.
func (m *Manager) closeKeyedSessionSync(agentID, sessionKey, reason string) {
	if m == nil || sessionKey == "" {
		return
	}
	if cb := m.claudeBackend(); cb != nil {
		cb.CloseKeyedSessionSync(agentID, sessionKey, reason)
	}
	if ab, ok := m.backends[ToolGeminiAgy].(*AgyBackend); ok {
		ab.CloseKeyedSessionSync(agentID, sessionKey)
	}
	if pb, ok := m.backends[ToolPi].(*PiBackend); ok {
		pb.CloseKeyedSessionSync(agentID, sessionKey)
	}
}
