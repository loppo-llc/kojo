package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/store"
)

// ErrThreadGoalBound is returned by Rewind while a Codex goal is bound to the
// thread's native session.
var ErrThreadGoalBound = errors.New("a Codex goal is bound to this thread")

// threadFreshSessionNamespace holds one kv row per thread whose native backend
// session must be discarded before its next turn.
const threadFreshSessionNamespace = "thread.fresh_session"

// keyedThreadRewoundReason is the close reason for a thread's lingering keyed
// process when the thread is rewound.
const keyedThreadRewoundReason = "スレッドが巻き戻されました"

type threadFreshState struct {
	mu      sync.Mutex
	pending map[string]bool
}

// ThreadRewindResult reports what Rewind removed.
type ThreadRewindResult struct {
	MessagesRemoved int64 `json:"messagesRemoved"`
}

// Rewind rolls a thread back to just before msgID: the message and everything
// after it leave the transcript, and the thread's native backend session is
// discarded before the next turn.
func (m *ThreadManager) Rewind(threadID, msgID string) (*ThreadRewindResult, error) {
	if msgID == "" {
		return nil, fmt.Errorf("%w: message id required", ErrMessageNotFound)
	}
	m.mu.Lock()
	th, err := m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	ticket, ok := m.threadTurns.TryReserve(threadID)
	if !ok {
		m.mu.Unlock()
		return nil, ErrAgentBusy
	}
	defer ticket.Release()
	agentID := th.AgentID
	sessionKey := th.SessionKey
	db := getGlobalStore()
	if db == nil {
		m.mu.Unlock()
		return nil, errStoreNotReady
	}
	binding, err := goalBindingFor(agentID, sessionKey)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("read thread session ref: %w", err)
	}
	if binding != nil && binding.State != nil {
		m.mu.Unlock()
		return nil, ErrThreadGoalBound
	}
	ctx, cancel := transcriptCtx()
	defer cancel()
	if err := m.setThreadFreshSession(threadID); err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("mark thread session for reset: %w", err)
	}
	res, err := db.TruncateThreadMessagesFrom(ctx, threadID, msgID)
	if err != nil {
		m.mu.Unlock()
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrMessageNotFound, msgID)
		}
		return nil, err
	}
	if res.HeadID == "" {
		delete(m.latestMsgID, threadID)
	} else {
		m.latestMsgID[threadID] = res.HeadID
	}
	m.resetThreadAutoTitleLocked(ctx, th, res)
	m.mu.Unlock()

	if m.agentMgr != nil {
		if cb := m.agentMgr.claudeBackend(); cb != nil {
			cb.CloseKeyedSessionSync(agentID, sessionKey, keyedThreadRewoundReason)
		}
	}
	m.logger.Info("thread rewound", "thread", threadID, "agent", agentID, "fromMsg", msgID, "messages", res.Removed)
	return &ThreadRewindResult{MessagesRemoved: res.Removed}, nil
}

func (m *ThreadManager) resetThreadAutoTitleLocked(ctx context.Context, th *Thread, res *store.ThreadTruncateResult) {
	if res.HeadID != "" || th.Name == DefaultThreadName {
		return
	}
	if title := deriveThreadTitle(res.BoundaryContent); title == "" || title != th.Name {
		return
	}
	if db := getGlobalStore(); db != nil {
		if _, err := db.UpdateThread(ctx, th.ID, "", func(r *store.ThreadRecord) error {
			r.Name = DefaultThreadName
			return nil
		}); err != nil {
			m.logger.Warn("failed to reset thread auto-title after rewind", "thread", th.ID, "err", err)
			return
		}
	}
	th.Name = DefaultThreadName
	th.UpdatedAt = time.Now().Format(time.RFC3339)
}

func (m *ThreadManager) setThreadFreshSession(threadID string) error {
	if db := getGlobalStore(); db != nil {
		ctx, cancel := transcriptCtx()
		defer cancel()
		if _, err := db.PutKV(ctx, &store.KVRecord{
			Namespace: threadFreshSessionNamespace,
			Key:       threadID,
			Value:     "1",
			Type:      store.KVTypeString,
			Scope:     store.KVScopeLocal,
		}, store.KVPutOptions{}); err != nil {
			return err
		}
	}
	m.threadFresh.mu.Lock()
	if m.threadFresh.pending == nil {
		m.threadFresh.pending = make(map[string]bool)
	}
	m.threadFresh.pending[threadID] = true
	m.threadFresh.mu.Unlock()
	return nil
}

func (m *ThreadManager) threadFreshSessionPending(threadID string) bool {
	m.threadFresh.mu.Lock()
	pending := m.threadFresh.pending[threadID]
	m.threadFresh.mu.Unlock()
	if pending {
		return true
	}
	db := getGlobalStore()
	if db == nil {
		return false
	}
	ctx, cancel := transcriptCtx()
	defer cancel()
	_, err := db.GetKV(ctx, threadFreshSessionNamespace, threadID)
	if err == nil {
		return true
	}
	if !errors.Is(err, store.ErrNotFound) {
		m.logger.Warn("thread fresh-session marker lookup failed", "thread", threadID, "err", err)
		return true
	}
	return false
}

func (m *ThreadManager) clearThreadFreshSession(threadID string) {
	if db := getGlobalStore(); db != nil {
		ctx, cancel := transcriptCtx()
		defer cancel()
		if err := db.DeleteKV(ctx, threadFreshSessionNamespace, threadID, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
			m.logger.Warn("thread fresh-session marker clear failed", "thread", threadID, "err", err)
			return
		}
	}
	m.threadFresh.mu.Lock()
	delete(m.threadFresh.pending, threadID)
	m.threadFresh.mu.Unlock()
}
