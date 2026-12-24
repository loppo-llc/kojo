package agent

import (
	"strings"
	"time"
	"unicode/utf8"
)

// attentionReasonMaxRunes caps the operator-facing note attached to a
// raise. The reason renders inline in the dashboard row, so anything
// longer would push the rest of the row off-screen rather than inform.
// Longer input is truncated, not rejected — a page must never fail
// because the agent was verbose.
const attentionReasonMaxRunes = 200

// attentionMaxItems caps how many unacknowledged pages are stacked per
// agent so a runaway loop cannot grow memory without bound. When the cap
// is exceeded the oldest entries are dropped.
const attentionMaxItems = 20

// attentionEntry is one outstanding page: the optional operator-facing
// note plus when it was raised (surfaced as a relative time in the UI).
type attentionEntry struct {
	reason string
	at     time.Time
}

// AttentionItem is the JSON-friendly snapshot of a single stacked page.
type AttentionItem struct {
	Reason string `json:"reason,omitempty"`
	At     int64  `json:"at"`
}

// truncateAttentionReason normalises the agent-supplied note: collapse
// the whole thing to a single line (the UI renders one line; an embedded
// newline would just be dropped mid-render) and cap the length.
func truncateAttentionReason(reason string) string {
	reason = strings.TrimSpace(strings.Join(strings.Fields(reason), " "))
	if utf8.RuneCountInString(reason) <= attentionReasonMaxRunes {
		return reason
	}
	runes := []rune(reason)
	return strings.TrimSpace(string(runes[:attentionReasonMaxRunes])) + "…"
}

// RaiseAttention stacks a new "look at me" page for agentID and fires
// OnAttentionRaised. Unlike AskUserQuestion this does NOT block the turn:
// the agent keeps running, the dashboard highlights the row, and the chat
// stacks every unacknowledged page until the operator dismisses them.
//
// Every call is a distinct page appended to the agent's stack (oldest
// dropped past attentionMaxItems) AND re-notifies — the agent only calls
// this deliberately, and a second call means it has something new to say.
//
// Returns the entry this call stored — NOT a re-read of the map. A
// concurrent raise may have already been appended after it by the time
// this returns, and echoing the caller's own (reason, at) back is both
// the honest answer and the only way to keep the pair from tearing across
// two raises.
func (m *Manager) RaiseAttention(agentID, reason string) (string, time.Time) {
	reason = truncateAttentionReason(reason)
	now := time.Now()
	m.busyMu.Lock()
	if m.attention == nil {
		m.attention = make(map[string][]attentionEntry)
	}
	entries := m.attention[agentID]
	// The millisecond timestamp uniquely identifies each stacked page for
	// ClearAttentionAt, so a new raise must strictly advance past the
	// latest stored timestamp.
	if n := len(entries); n > 0 && now.UnixMilli() <= entries[n-1].at.UnixMilli() {
		now = entries[n-1].at.Add(time.Millisecond)
	}
	entries = append(entries, attentionEntry{reason: reason, at: now})
	if len(entries) > attentionMaxItems {
		// Copy into a fresh slice so the dropped prefix does not stay
		// pinned in the backing array.
		trimmed := make([]attentionEntry, attentionMaxItems)
		copy(trimmed, entries[len(entries)-attentionMaxItems:])
		entries = trimmed
	}
	m.attention[agentID] = entries
	m.busyMu.Unlock()
	if m.OnAttentionRaised != nil {
		// Own goroutine, mirroring OnQuestionRaised: a slow web-push
		// send must not stall the agent's HTTP request.
		go m.OnAttentionRaised(agentID, reason, now)
	}
	return reason, now
}

// ClearAttention drops all outstanding pages for agentID and reports
// whether at least one was actually cleared. Idempotent.
func (m *Manager) ClearAttention(agentID string) bool {
	m.busyMu.Lock()
	had := len(m.attention[agentID]) > 0
	delete(m.attention, agentID)
	m.busyMu.Unlock()
	return had
}

// ClearAttentionAt drops only the stacked page raised at atMillis for
// agentID, leaving all other pages untouched. It reports whether a
// matching page was found and removed.
func (m *Manager) ClearAttentionAt(agentID string, atMillis int64) bool {
	m.busyMu.Lock()
	defer m.busyMu.Unlock()
	entries := m.attention[agentID]
	idx := -1
	for i, e := range entries {
		if e.at.UnixMilli() == atMillis {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	if len(entries) == 1 {
		delete(m.attention, agentID)
		return true
	}
	next := make([]attentionEntry, 0, len(entries)-1)
	next = append(next, entries[:idx]...)
	next = append(next, entries[idx+1:]...)
	m.attention[agentID] = next
	return true
}

// AttentionFor returns the latest outstanding page for agentID, if any.
func (m *Manager) AttentionFor(agentID string) (raised bool, reason string, at time.Time) {
	m.busyMu.Lock()
	defer m.busyMu.Unlock()
	entries := m.attention[agentID]
	if len(entries) == 0 {
		return false, "", time.Time{}
	}
	latest := entries[len(entries)-1]
	return true, latest.reason, latest.at
}

// AttentionsFor returns all outstanding pages for agentID ordered newest
// first, or nil when none are raised.
func (m *Manager) AttentionsFor(agentID string) []AttentionItem {
	m.busyMu.Lock()
	defer m.busyMu.Unlock()
	entries := m.attention[agentID]
	if len(entries) == 0 {
		return nil
	}
	out := make([]AttentionItem, len(entries))
	for i := range entries {
		e := entries[len(entries)-1-i]
		out[i] = AttentionItem{
			Reason: e.reason,
			At:     e.at.UnixMilli(),
		}
	}
	return out
}

// applyAttention folds the live page state onto a copied Agent for the
// list/read responses. Never call it on an agent that may be Saved — the
// fields are runtime-only (and defensively stripped in store.go).
func (m *Manager) applyAttention(a *Agent) {
	if a == nil {
		return
	}
	items := m.AttentionsFor(a.ID)
	if len(items) == 0 {
		a.Attention = false
		a.AttentionReason = ""
		a.AttentionAt = 0
		a.AttentionCount = 0
		return
	}
	a.Attention = true
	a.AttentionReason = items[0].Reason
	a.AttentionAt = items[0].At
	a.AttentionCount = len(items)
}
