package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/chathistory"
	"github.com/loppo-llc/kojo/internal/store"
)

// ThreadManager manages private human↔agent side-threads.
// Completely separate from GroupDMManager: threads belong to exactly one agent,
// never accept additional members, never fan out notifications, and are never
// listed to agents.
type ThreadManager struct {
	mu           sync.Mutex
	threads      map[string]*Thread
	bySessionKey map[string]string // sessionKey -> threadID
	latestMsgID  map[string]string // threadID -> latest message ID
	deleting     map[string]bool   // threads currently being archived
	agentMgr     *Manager
	logger       *slog.Logger

	// OnThreadReply is called when a thread turn finishes on its own and its
	// reply has been persisted (not on operator stop or archive). Wired by
	// server.go to push an "agent_chat_done" web-push carrying the thread ID.
	OnThreadReply func(agentID, threadID string, msg *ThreadMessage)

	patchMus keyedMutex

	// threadTurns serializes turn execution per thread so rapid user posts
	// never --resume the same backend session concurrently.
	threadTurns   keyedFIFO
	threadQueueMu sync.Mutex
	threadQueued  map[string]map[string]struct{}

	// threadFresh marks threads whose next turn must start a fresh native
	// session (Rewind). Persisted in kv; see thread_rewind.go.
	threadFresh threadFreshState

	// threadSteerMus serializes persist→inject→rollback with arrival snapshot
	// admission for one thread without blocking unrelated threads.
	threadSteerMus keyedMutex

	threadCancelMu        sync.Mutex
	threadCancels         map[string]context.CancelCauseFunc
	threadFinalizeCancels map[string]context.CancelFunc
	threadStopped         map[string]bool

	oneShot                 func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error)
	holderAttachmentCapture bool
	remoteThreadMembers     bool
	steerOneShot            func(ctx context.Context, agentID, sessionKey, text string) error

	threadLiveMu sync.Mutex
	threadLive   map[string]*threadLiveState
}

// threadLiveState is the in-memory live snapshot of an in-flight thread turn.
type threadLiveState struct {
	Status      string
	Thinking    string
	Text        string
	ToolUses    []ToolUse
	Model       string
	Effort      string
	UpdatedAt   time.Time
	SteerSealed bool
}

// ThreadLiveSnapshot is a defensive copy of a thread's live turn state.
type ThreadLiveSnapshot struct {
	Status   string    `json:"status,omitempty"`
	Thinking string    `json:"thinking,omitempty"`
	Text     string    `json:"text,omitempty"`
	ToolUses []ToolUse `json:"toolUses,omitempty"`
	Model    string    `json:"model,omitempty"`
	Effort   string    `json:"effort,omitempty"`
}

// NewThreadManager creates a new ThreadManager and loads existing threads from store.
func NewThreadManager(agentMgr *Manager, logger *slog.Logger) *ThreadManager {
	if logger == nil {
		logger = slog.Default()
	}
	m := &ThreadManager{
		threads:               make(map[string]*Thread),
		bySessionKey:          make(map[string]string),
		latestMsgID:           make(map[string]string),
		deleting:              make(map[string]bool),
		agentMgr:              agentMgr,
		logger:                logger,
		threadCancels:         make(map[string]context.CancelCauseFunc),
		threadFinalizeCancels: make(map[string]context.CancelFunc),
		threadStopped:         make(map[string]bool),
		threadLive:            make(map[string]*threadLiveState),
	}
	m.load()
	return m
}

func (m *ThreadManager) load() {
	db := getGlobalStore()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	recs, err := db.ListThreads(ctx)
	if err != nil {
		m.logger.Warn("failed to load threads from store", "err", err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range recs {
		th := threadRecordToThread(rec)
		m.threads[th.ID] = th
		m.bySessionKey[th.SessionKey] = th.ID
		if headID, herr := loadLatestThreadMessageID(th.ID); herr == nil && headID != "" {
			m.latestMsgID[th.ID] = headID
		}
	}
}

func threadRecordToThread(rec *store.ThreadRecord) *Thread {
	return &Thread{
		ID:         rec.ID,
		AgentID:    rec.AgentID,
		Name:       rec.Name,
		SessionKey: rec.SessionKey,
		CreatedAt:  normalizeTimestamp(millisToRFC3339(rec.CreatedAt)),
		UpdatedAt:  normalizeTimestamp(millisToRFC3339(rec.UpdatedAt)),
	}
}

// LockPatch returns a per-thread mutex acquired across If-Match-gated mutations.
func (m *ThreadManager) LockPatch(threadID string) (release func()) {
	return m.patchMus.Lock(threadID)
}

// SetOneShotForTesting overrides the one-shot chat function used for thread turns.
func (m *ThreadManager) SetOneShotForTesting(fn func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error)) {
	m.oneShot = fn
	m.holderAttachmentCapture = false
	m.remoteThreadMembers = false
}

// SetOneShotRouter installs the Hub holder-aware one-shot router.
func (m *ThreadManager) SetOneShotRouter(fn func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error)) {
	m.oneShot = fn
	m.holderAttachmentCapture = true
	m.remoteThreadMembers = true
}

// SetOneShotSteerRouter installs the Hub holder-aware steer router.
func (m *ThreadManager) SetOneShotSteerRouter(fn func(ctx context.Context, agentID, sessionKey, text string) error) {
	m.steerOneShot = fn
}

func (m *ThreadManager) lookupAgent(id string) (*Agent, bool) {
	if m.agentMgr == nil {
		return nil, false
	}
	if a, ok := m.agentMgr.Get(id); ok {
		return a, true
	}
	if !m.remoteThreadMembers {
		return nil, false
	}
	return m.agentMgr.GetRemoteHeld(id)
}

func (m *ThreadManager) copyThread(th *Thread) *Thread {
	cp := *th
	if a, ok := m.lookupAgent(th.AgentID); ok {
		cp.AgentName = a.Name
	}
	return &cp
}

func (m *ThreadManager) liveThreadLocked(id string) (*Thread, error) {
	if m.deleting[id] {
		return nil, fmt.Errorf("%w: %s", ErrThreadNotFound, id)
	}
	th, ok := m.threads[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrThreadNotFound, id)
	}
	return th, nil
}

// Create always creates a new thread for agentID (no dedup).
func (m *ThreadManager) Create(agentID string) (*Thread, error) {
	if agentID == "" {
		return nil, fmt.Errorf("%w: empty agent id", ErrAgentNotFound)
	}
	a, ok := m.lookupAgent(agentID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAgentNotFound, agentID)
	}
	if a.Archived {
		return nil, fmt.Errorf("%w: %s", ErrAgentArchived, agentID)
	}

	now := time.Now().Format(time.RFC3339)
	id := generateThreadID()
	th := &Thread{
		ID:         id,
		AgentID:    agentID,
		AgentName:  a.Name,
		Name:       DefaultThreadName,
		SessionKey: ThreadSessionKeyPrefix + id,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	m.mu.Lock()
	// Re-check active under lock to guard against concurrent archive/delete.
	a, ok = m.lookupAgent(agentID)
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAgentNotFound, agentID)
	}
	if a.Archived {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAgentArchived, agentID)
	}
	m.threads[th.ID] = th
	m.bySessionKey[th.SessionKey] = th.ID

	if db := getGlobalStore(); db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ts := parseAgentRFC3339Millis(now)
		_, err := db.InsertThread(ctx, &store.ThreadRecord{
			ID:         th.ID,
			AgentID:    th.AgentID,
			Name:       th.Name,
			SessionKey: th.SessionKey,
		}, store.ThreadInsertOptions{CreatedAt: ts, UpdatedAt: ts})
		cancel()
		if err != nil {
			delete(m.threads, th.ID)
			delete(m.bySessionKey, th.SessionKey)
			m.mu.Unlock()
			return nil, fmt.Errorf("persist new thread: %w", err)
		}
	}
	cp := m.copyThread(th)
	m.mu.Unlock()
	m.logger.Info("thread created", "id", th.ID, "agent", agentID)
	return cp, nil
}

// Get returns a defensive copy of the live thread by ID.
func (m *ThreadManager) Get(id string) (*Thread, bool) {
	m.mu.Lock()
	th, err := m.liveThreadLocked(id)
	if err != nil {
		m.mu.Unlock()
		return nil, false
	}
	cp := *th
	m.mu.Unlock()
	if a, ok := m.lookupAgent(cp.AgentID); ok {
		cp.AgentName = a.Name
	}
	return &cp, true
}

// GetBySessionKey returns a defensive copy of the live thread matching sessionKey.
func (m *ThreadManager) GetBySessionKey(sessionKey string) (*Thread, bool) {
	m.mu.Lock()
	id, ok := m.bySessionKey[sessionKey]
	if !ok {
		m.mu.Unlock()
		return nil, false
	}
	th, err := m.liveThreadLocked(id)
	if err != nil {
		m.mu.Unlock()
		return nil, false
	}
	cp := *th
	m.mu.Unlock()
	if a, ok := m.lookupAgent(cp.AgentID); ok {
		cp.AgentName = a.Name
	}
	return &cp, true
}

// List returns all live threads.
func (m *ThreadManager) List() []*Thread {
	m.mu.Lock()
	out := make([]*Thread, 0, len(m.threads))
	for id, th := range m.threads {
		if m.deleting[id] {
			continue
		}
		cp := *th
		out = append(out, &cp)
	}
	m.mu.Unlock()
	for _, th := range out {
		if a, ok := m.lookupAgent(th.AgentID); ok {
			th.AgentName = a.Name
		}
	}
	return out
}

// ListForAgent returns all live threads belonging to agentID.
func (m *ThreadManager) ListForAgent(agentID string) []*Thread {
	m.mu.Lock()
	var out []*Thread
	for id, th := range m.threads {
		if m.deleting[id] || th.AgentID != agentID {
			continue
		}
		cp := *th
		out = append(out, &cp)
	}
	m.mu.Unlock()
	if len(out) > 0 {
		if a, ok := m.lookupAgent(agentID); ok {
			for _, th := range out {
				th.AgentName = a.Name
			}
		}
	}
	return out
}

// Rename updates a thread's title. UI-only metadata: never injects a system
// message into the agent's main chat.
func (m *ThreadManager) Rename(ctx context.Context, id, name, ifMatchETag string) (*Thread, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, "", errors.New("name is required")
	}
	m.mu.Lock()
	th, err := m.liveThreadLocked(id)
	if err != nil {
		m.mu.Unlock()
		return nil, "", err
	}
	var etag string
	if db := getGlobalStore(); db != nil {
		rec, uerr := db.UpdateThread(ctx, id, ifMatchETag, func(r *store.ThreadRecord) error {
			r.Name = name
			return nil
		})
		if uerr != nil {
			m.mu.Unlock()
			return nil, "", uerr
		}
		etag = rec.ETag
		th.UpdatedAt = normalizeTimestamp(millisToRFC3339(rec.UpdatedAt))
	} else {
		th.UpdatedAt = time.Now().Format(time.RFC3339)
	}
	th.Name = name
	cp := *th
	m.mu.Unlock()
	if a, ok := m.lookupAgent(cp.AgentID); ok {
		cp.AgentName = a.Name
	}
	return &cp, etag, nil
}

// Delete archives (tombstones) a thread, aborts any in-flight turn, closes any
// lingering keyed backend session, and removes its session artifacts.
func (m *ThreadManager) Delete(id string) error {
	m.mu.Lock()
	th, ok := m.threads[id]
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrThreadNotFound, id)
	}
	agentID := th.AgentID
	sessionKey := th.SessionKey
	m.deleting[id] = true
	m.mu.Unlock()

	if db := getGlobalStore(); db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := db.SoftDeleteThread(ctx, id)
		cancel()
		if err != nil {
			m.mu.Lock()
			delete(m.deleting, id)
			m.mu.Unlock()
			return fmt.Errorf("tombstone thread: %w", err)
		}
	}

	m.mu.Lock()
	delete(m.threads, id)
	delete(m.bySessionKey, sessionKey)
	delete(m.latestMsgID, id)
	delete(m.deleting, id)
	m.mu.Unlock()

	m.cancelThreadTurn(id)
	if m.agentMgr != nil {
		if cb := m.agentMgr.claudeBackend(); cb != nil {
			cb.CloseKeyedSessionSync(agentID, sessionKey, keyedThreadDeletedReason)
		}
		m.agentMgr.dropKeyedNotesAfterExitNotices(agentID, sessionKey)
	}
	removeClaudeSession(agentID, sessionKey)
	m.clearThreadFreshSession(id)

	m.logger.Info("thread deleted", "id", id, "agent", agentID)
	return nil
}

// RemoveAgent archives every thread belonging to agentID (called when the
// agent itself is archived or deleted).
func (m *ThreadManager) RemoveAgent(agentID string) {
	m.mu.Lock()
	var ids []string
	for id, th := range m.threads {
		if th.AgentID == agentID && !m.deleting[id] {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()

	for _, id := range ids {
		releasePatch := m.LockPatch(id)
		_ = m.Delete(id)
		releasePatch()
	}
}

// detachAgentRuntime is called when an agent's runtime leaves this peer during
// a device switch. Threads are durable shared state and stay intact.
func (m *ThreadManager) detachAgentRuntime(agentID string) {
	// Intentionally a no-op: thread state lives in the DB and turns route to
	// whichever peer holds the agent.
}

func (m *ThreadManager) touchStore(threadID, updatedAt string) {
	db := getGlobalStore()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ts := parseAgentRFC3339Millis(updatedAt)
	if err := db.TouchThread(ctx, threadID, ts); err != nil {
		m.logger.Warn("failed to bump thread updated_at in store", "id", threadID, "err", err)
	}
}

// Messages returns paginated messages for threadID plus the current head ID.
func (m *ThreadManager) Messages(threadID string, limit int, before string) ([]*ThreadMessage, bool, string, error) {
	m.mu.Lock()
	_, err := m.liveThreadLocked(threadID)
	m.mu.Unlock()
	if err != nil {
		return nil, false, "", err
	}
	msgs, hasMore, headID, err := loadThreadMessages(threadID, limit, before)
	if err != nil {
		return nil, false, "", err
	}
	m.mu.Lock()
	_, err = m.liveThreadLocked(threadID)
	m.mu.Unlock()
	if err != nil {
		return nil, false, "", err
	}
	return msgs, hasMore, headID, nil
}

// ClearMessages tombstones every live message in threadID.
func (m *ThreadManager) ClearMessages(ctx context.Context, threadID string) (int64, error) {
	m.mu.Lock()
	_, err := m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		return 0, err
	}
	db := getGlobalStore()
	if db == nil {
		m.mu.Unlock()
		return 0, errStoreNotReady
	}
	n, err := db.SoftDeleteThreadMessages(ctx, threadID)
	if err != nil {
		m.mu.Unlock()
		return 0, err
	}
	delete(m.latestMsgID, threadID)
	m.mu.Unlock()
	return n, nil
}

// LatestMessageID returns the cached latest message ID for threadID.
func (m *ThreadManager) LatestMessageID(threadID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.latestMsgID[threadID]
}

// PostUserMessage appends an operator message and triggers a thread turn.
func (m *ThreadManager) PostUserMessage(ctx context.Context, threadID, content string, attachments []MessageAttachment) (*ThreadMessage, error) {
	return m.postUserMessage(ctx, threadID, content, attachments, false)
}

// PostSteerMessage appends an operator message into an active turn without
// spawning a new turn.
func (m *ThreadManager) PostSteerMessage(ctx context.Context, threadID, content string, attachments []MessageAttachment) (*ThreadMessage, error) {
	return m.postUserMessage(ctx, threadID, content, attachments, true)
}

func (m *ThreadManager) postUserMessage(ctx context.Context, threadID, content string, attachments []MessageAttachment, isSteer bool) (*ThreadMessage, error) {
	m.mu.Lock()
	th, err := m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	agentID := th.AgentID
	threadName := th.Name
	sessionKey := th.SessionKey
	m.mu.Unlock()

	// Gate against an active restart drain BEFORE persisting the message so
	// unconfirmed sends never leave an orphan user row behind. For non-steer
	// posts, hold a preparing slot until the async worker enters ChatOneShot so
	// WaitAllChatsIdle cannot observe idle in the gap between return and launch.
	releasePending := func() {}
	if !isSteer && m.agentMgr != nil {
		var gateErr error
		releasePending, gateErr = m.agentMgr.BeginPendingTurn(ctx, agentID)
		if gateErr != nil {
			return nil, gateErr
		}
	}
	allowDuringRestart := AllowDuringRestartFromContext(ctx)

	m.mu.Lock()
	th, err = m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		releasePending()
		return nil, err
	}
	agentID = th.AgentID
	threadName = th.Name
	sessionKey = th.SessionKey

	msg := newThreadMessage(UserSenderID, UserSenderName, content, attachments)
	if err := appendThreadMessage(threadID, msg); err != nil {
		m.mu.Unlock()
		releasePending()
		return nil, fmt.Errorf("store message: %w", err)
	}

	m.latestMsgID[threadID] = msg.ID
	th.UpdatedAt = time.Now().Format(time.RFC3339)
	updatedAt := th.UpdatedAt
	var turn, arrival *fifoReservation
	if !isSteer {
		turn, arrival = m.threadTurns.ReservePair(threadID)
		m.registerThreadQueued(threadID, msg.ID)
	}
	m.mu.Unlock()

	m.touchStore(threadID, updatedAt)

	if !isSteer {
		go m.runThreadTurnReserved(agentID, threadID, sessionKey, threadName, msg, turn, arrival, allowDuringRestart, releasePending)
	} else {
		releasePending()
	}
	return msg, nil
}

// Steer injects an operator message into the currently running thread turn.
func (m *ThreadManager) Steer(ctx context.Context, threadID, content string) (*ThreadMessage, error) {
	if err := m.agentMgr.CheckRestartGate(ctx); err != nil {
		return nil, err
	}
	active, _ := m.ThreadLive(threadID)
	if !active {
		return nil, ErrAgentNotBusy
	}
	release := m.threadSteerMus.Lock(threadID)
	defer release()
	active, _ = m.ThreadLive(threadID)
	if !active {
		return nil, ErrAgentNotBusy
	}
	if m.threadSteerSealed(threadID) {
		return nil, ErrAgentNotBusy
	}
	msg, err := m.PostSteerMessage(ctx, threadID, content, nil)
	if err != nil {
		return nil, err
	}
	agentID, sessionKey := m.threadIdentity(threadID)
	steerOneShot := m.steerOneShot
	if steerOneShot == nil {
		steerOneShot = func(_ context.Context, _, sessionKey, text string) error {
			return m.agentMgr.SteerOneShot(sessionKey, text)
		}
	}
	if err := steerOneShot(ctx, agentID, sessionKey, content); err != nil {
		if errors.Is(err, ErrSteerDeliveryUncertain) {
			return nil, err
		}
		if rollbackErr := m.rollbackSteerMessage(threadID, msg.ID); rollbackErr != nil {
			return nil, fmt.Errorf("steer injection failed: %w (rollback failed: %v)", err, rollbackErr)
		}
		return nil, err
	}
	return msg, nil
}

func (m *ThreadManager) rollbackSteerMessage(threadID, messageID string) error {
	db := getGlobalStore()
	if db == nil {
		return errStoreNotReady
	}
	rollbackCtx, cancel := transcriptCtx()
	defer cancel()
	m.mu.Lock()
	head, err := db.RollbackThreadMessage(rollbackCtx, threadID, messageID)
	if err == nil {
		m.latestMsgID[threadID] = head
	}
	m.mu.Unlock()
	return err
}

func (m *ThreadManager) threadIdentity(threadID string) (agentID, sessionKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, err := m.liveThreadLocked(threadID)
	if err != nil {
		return "", ""
	}
	return th.AgentID, th.SessionKey
}

func (m *ThreadManager) threadSteerSealed(threadID string) bool {
	m.threadLiveMu.Lock()
	defer m.threadLiveMu.Unlock()
	st := m.threadLive[threadID]
	return st != nil && st.SteerSealed
}

func (m *ThreadManager) sealThreadSteer(threadID string) error {
	m.threadLiveMu.Lock()
	defer m.threadLiveMu.Unlock()
	st := m.threadLive[threadID]
	if st == nil {
		return ErrAgentNotBusy
	}
	st.SteerSealed = true
	return nil
}

// ThreadBusy reports whether threadID has a turn running or queued.
func (m *ThreadManager) ThreadBusy(threadID string) bool {
	m.threadLiveMu.Lock()
	_, live := m.threadLive[threadID]
	m.threadLiveMu.Unlock()
	if live {
		return true
	}
	m.threadQueueMu.Lock()
	defer m.threadQueueMu.Unlock()
	return len(m.threadQueued[threadID]) > 0
}

// ThreadLive returns the defensive copy of a thread's in-flight turn snapshot.
func (m *ThreadManager) ThreadLive(threadID string) (active bool, snapshot ThreadLiveSnapshot) {
	m.threadLiveMu.Lock()
	defer m.threadLiveMu.Unlock()
	st, ok := m.threadLive[threadID]
	if !ok {
		return false, ThreadLiveSnapshot{}
	}
	toolUses := make([]ToolUse, len(st.ToolUses))
	for i, tu := range st.ToolUses {
		toolUses[i] = tu
		if len(tu.Children) > 0 {
			toolUses[i].Children = append([]ToolUse(nil), tu.Children...)
		}
	}
	return true, ThreadLiveSnapshot{
		Status:   st.Status,
		Thinking: st.Thinking,
		Text:     st.Text,
		ToolUses: toolUses,
		Model:    st.Model,
		Effort:   st.Effort,
	}
}

func (m *ThreadManager) startThreadLive(threadID, model, effort string) {
	m.threadLiveMu.Lock()
	m.threadLive[threadID] = &threadLiveState{Model: model, Effort: effort, UpdatedAt: time.Now()}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) endThreadLive(threadID string) {
	m.threadLiveMu.Lock()
	delete(m.threadLive, threadID)
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) updateThreadLiveStatus(threadID, status string) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		st.Status = status
		st.UpdatedAt = time.Now()
	}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) appendThreadLiveThinking(threadID, delta string) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		st.Thinking += delta
		st.UpdatedAt = time.Now()
	}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) appendThreadLiveText(threadID, delta string) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		st.Text += delta
		st.UpdatedAt = time.Now()
	}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) appendThreadLiveToolUse(threadID string, tu ToolUse) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		st.ToolUses = append(st.ToolUses, tu)
		st.UpdatedAt = time.Now()
	}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) setThreadLiveToolOutput(threadID, id, name, output string) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		matchToolOutput(st.ToolUses, id, name, output)
		st.UpdatedAt = time.Now()
	}
	m.threadLiveMu.Unlock()
}

func findThreadLiveToolUse(st *threadLiveState, id string) int {
	for i := range st.ToolUses {
		if st.ToolUses[i].ID == id {
			return i
		}
	}
	return -1
}

func (m *ThreadManager) appendThreadLiveChildToolUse(threadID, parentID string, tu ToolUse) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		if idx := findThreadLiveToolUse(st, parentID); idx >= 0 {
			st.ToolUses[idx].Children = append(st.ToolUses[idx].Children, tu)
			st.UpdatedAt = time.Now()
		}
	}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) setThreadLiveChildToolOutput(threadID, parentID, id, name, output string) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		if idx := findThreadLiveToolUse(st, parentID); idx >= 0 {
			matchToolOutput(st.ToolUses[idx].Children, id, name, output)
			st.UpdatedAt = time.Now()
		}
	}
	m.threadLiveMu.Unlock()
}

func (m *ThreadManager) appendThreadLiveChildText(threadID, parentID, delta string) {
	m.threadLiveMu.Lock()
	if st, ok := m.threadLive[threadID]; ok {
		if idx := findThreadLiveToolUse(st, parentID); idx >= 0 {
			children := st.ToolUses[idx].Children
			if n := len(children); n > 0 && children[n-1].Name == "" {
				children[n-1].Text += delta
			} else {
				children = append(children, ToolUse{Text: delta})
			}
			st.ToolUses[idx].Children = children
			st.UpdatedAt = time.Now()
		}
	}
	m.threadLiveMu.Unlock()
}

// threadSystemPromptExtra is appended to the system prompt for a thread turn.
const threadSystemPromptExtra = "You are in a temporary side-thread with the human operator — a parallel, throwaway conversation. It is fully isolated from your main conversation and from every other room: nothing said here appears in your main chat, and your main chat's context is not carried into this thread. Always answer the operator's message — directly and concisely; a brief acknowledgement is fine when there is nothing more to add. Do NOT use curl or any API call to reply — just write your reply as your normal response and it will be posted into the thread automatically."

func threadAttachmentStageDir(agentID, threadID string) string {
	return filepath.Join(agentDir(agentID), ".kojo", "thread-attach-"+threadID)
}

func threadSystemPrompt(stageDir string) string {
	return threadSystemPromptExtra + "\n\n" + threadAttachmentPrompt(stageDir)
}

func threadAttachmentPrompt(stageDir string) string {
	return fmt.Sprintf("File attachments in this thread: stage each file as `%s/<basename>` (`mkdir -p` first; a symlink to the file also works). Use this exact thread-specific directory, not `.kojo/attach`; Kojo ingests files from it while the reply is in progress and attaches them to this thread reply. Whenever this turn produces a file the operator is meant to see or use (a document, PDF, image, audio, data export, etc.), attach it this way even if they did not explicitly ask for an attachment — do not just print its path. You need not repeat the path in your reply.", stageDir)
}

func (m *ThreadManager) registerThreadQueued(threadID, messageID string) {
	if threadID == "" || messageID == "" {
		return
	}
	m.threadQueueMu.Lock()
	if m.threadQueued == nil {
		m.threadQueued = make(map[string]map[string]struct{})
	}
	if m.threadQueued[threadID] == nil {
		m.threadQueued[threadID] = make(map[string]struct{})
	}
	m.threadQueued[threadID][messageID] = struct{}{}
	m.threadQueueMu.Unlock()
}

func (m *ThreadManager) unregisterThreadQueued(threadID, messageID string) {
	m.threadQueueMu.Lock()
	if queued := m.threadQueued[threadID]; queued != nil {
		delete(queued, messageID)
		if len(queued) == 0 {
			delete(m.threadQueued, threadID)
		}
	}
	m.threadQueueMu.Unlock()
}

func (m *ThreadManager) threadQueuedSnapshot(threadID string) map[string]struct{} {
	m.threadQueueMu.Lock()
	defer m.threadQueueMu.Unlock()
	queued := m.threadQueued[threadID]
	out := make(map[string]struct{}, len(queued))
	for id := range queued {
		out[id] = struct{}{}
	}
	return out
}

func (m *ThreadManager) runThreadTurnReserved(agentID, threadID, sessionKey, threadName string, msg *ThreadMessage, reservation, arrival *fifoReservation, allowDuringRestart bool, releasePending func()) {
	m.runThreadTurnPayloadLocked(agentID, threadID, sessionKey, threadName,
		m.renderThreadPayload(threadName, msg), msg.ID, msg.Content, msg.Attachments, false, "", reservation, arrival, nil, allowDuringRestart, releasePending)
}

type threadHandoffReservation struct {
	mu               sync.Mutex
	manager          *ThreadManager
	agentID          string
	threadID         string
	sessionKey       string
	threadName       string
	triggerMessageID string
	reservation      *fifoReservation
	activated        bool
	released         bool
}

func (r *threadHandoffReservation) Activate(ctx context.Context, prompt, expectedHolder string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released {
		return errors.New("WebUI thread arrival reservation was released")
	}
	if r.activated {
		return nil
	}
	r.manager.mu.Lock()
	th, err := r.manager.liveThreadLocked(r.threadID)
	if err == nil && th.AgentID != r.agentID {
		err = errors.New("thread does not belong to this agent")
	}
	r.manager.mu.Unlock()
	if err != nil {
		return err
	}
	releaseSteer := r.manager.threadSteerMus.Lock(r.threadID)
	defer releaseSteer()
	history, err := r.manager.threadConversationSnapshot(ctx, r.threadID, r.triggerMessageID, r.agentID)
	if err != nil {
		return fmt.Errorf("capture WebUI thread arrival history: %w", err)
	}
	if err := r.manager.sealThreadSteer(r.threadID); err != nil {
		return fmt.Errorf("seal WebUI thread source turn: %w", err)
	}
	r.activated = true
	go r.manager.runThreadTurnPayloadLocked(r.agentID, r.threadID, r.sessionKey, r.threadName,
		"[system message]\n"+prompt, "", "", nil, true, expectedHolder, r.reservation, nil,
		append([]chathistory.HistoryMessage{}, history...), false, nil)
	return nil
}

func (r *threadHandoffReservation) Release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released || r.activated {
		return
	}
	r.released = true
	r.reservation.Release()
}

func (m *ThreadManager) runThreadTurnPayloadLocked(agentID, threadID, sessionKey, threadName, payload, historyBeforeID, firstUserMessage string, attachments []MessageAttachment, forceFresh bool, expectedHolder string, reservation, arrival *fifoReservation, presetHistory []chathistory.HistoryMessage, allowDuringRestart bool, releasePending func()) {
	if releasePending != nil {
		defer releasePending()
	}
	reservation.Wait()
	var arrivalReservation *threadHandoffReservation
	if arrival != nil {
		arrivalReservation = &threadHandoffReservation{
			manager: m, agentID: agentID, threadID: threadID, sessionKey: sessionKey,
			threadName: threadName, triggerMessageID: historyBeforeID, reservation: arrival,
		}
	}
	defer func() {
		reservation.Release()
		if historyBeforeID != "" {
			m.unregisterThreadQueued(threadID, historyBeforeID)
		}
		if arrivalReservation != nil {
			arrivalReservation.Release()
		}
	}()

	m.mu.Lock()
	_, err := m.liveThreadLocked(threadID)
	m.mu.Unlock()
	if err != nil {
		m.logger.Debug("thread turn skipped (thread archived)", "thread", threadID, "agent", agentID)
		return
	}
	rewound := m.threadFreshSessionPending(threadID)
	if rewound {
		forceFresh = true
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	if allowDuringRestart {
		ctx = WithAllowDuringRestart(ctx)
	}

	history := append([]chathistory.HistoryMessage(nil), presetHistory...)
	if presetHistory == nil {
		releaseSteer := m.threadSteerMus.Lock(threadID)
		history, err = m.threadConversationSnapshot(ctx, threadID, historyBeforeID, agentID)
		releaseSteer()
		if err != nil {
			m.handleThreadTurnError(threadID, agentID, payload, fmt.Errorf("capture thread history: %w", err))
			return
		}
	}
	if historyBeforeID != "" {
		filtered := history[:0]
		for _, msg := range history {
			if msg.MessageID != historyBeforeID {
				filtered = append(filtered, msg)
			}
		}
		history = filtered
	}

	m.threadCancelMu.Lock()
	m.threadCancels[threadID] = cancel
	delete(m.threadStopped, threadID)
	m.threadCancelMu.Unlock()
	defer func() {
		m.threadCancelMu.Lock()
		delete(m.threadCancels, threadID)
		delete(m.threadStopped, threadID)
		m.threadCancelMu.Unlock()
	}()

	oneShot := m.oneShot
	if oneShot == nil {
		oneShot = m.agentMgr.ChatOneShot
	}

	var agentModel, agentEffort string
	if a, ok := m.lookupAgent(agentID); ok {
		agentModel = a.Model
		agentEffort = a.Effort
	}
	m.startThreadLive(threadID, agentModel, agentEffort)
	defer m.endThreadLive(threadID)

	replyMessageID := generateThreadMessageID()
	attachmentStageDir := threadAttachmentStageDir(agentID, threadID)
	captureOnHolder := m.oneShot == nil || m.holderAttachmentCapture
	var attachmentWatcher *attachWatcher
	if !captureOnHolder {
		attachmentWatcher = m.agentMgr.watchAndStreamAttachmentsFromDir(ctx, agentID, replyMessageID, attachmentStageDir)
	}
	goal, goalErr := ParseGoalCommand(firstUserMessage)
	if goalErr != nil {
		m.handleThreadTurnError(threadID, agentID, payload, goalErr)
		return
	}
	if goal != nil && historyBeforeID != "" {
		goal.OperationID = sessionKey + ":" + historyBeforeID
	}
	oneShotOpts := OneShotOpts{
		Goal:                              goal,
		SessionKey:                        sessionKey,
		History:                           history,
		HistorySelfUserID:                 agentID,
		SystemPromptExtra:                 threadSystemPrompt(attachmentStageDir),
		DisableKojoAttachmentInstructions: true,
		Attachments:                       append([]MessageAttachment(nil), attachments...),
		ForceFreshSession:                 forceFresh,
		ExpectedHolderPeer:                expectedHolder,
		HandoffArrivalReservation:         arrivalReservation,
		LingerBackgroundTasks:             true,
	}
	if captureOnHolder {
		oneShotOpts.SystemPromptExtra = threadSystemPromptExtra
		oneShotOpts.ResponseAttachmentGroupID = threadID
		oneShotOpts.ResponseAttachmentMessageID = replyMessageID
	}
	events, err := oneShot(ctx, agentID, payload, oneShotOpts)
	if releasePending != nil {
		releasePending()
	}
	if err == nil && rewound {
		m.clearThreadFreshSession(threadID)
	}
	if err != nil {
		if attachmentWatcher != nil {
			m.agentMgr.deleteIngestedAttachments(attachmentWatcher.StopAndDrain())
		}
		if stageDir, ok := safeStageDirAt(agentID, attachmentStageDir, m.logger); ok {
			_ = os.RemoveAll(stageDir)
		}
		m.threadCancelMu.Lock()
		earlyStopped := m.threadStopped[threadID]
		delete(m.threadCancels, threadID)
		delete(m.threadStopped, threadID)
		m.threadCancelMu.Unlock()
		if earlyStopped && errors.Is(err, context.Canceled) {
			if _, perr := m.postThreadReply(threadID, agentID, "", agentModel, agentEffort, nil, "", nil, true); perr != nil {
				m.logger.Warn("failed to post stopped thread reply", "thread", threadID, "agent", agentID, "err", perr)
			}
			return
		}
		m.handleThreadTurnError(threadID, agentID, payload, err)
		return
	}

	m.consumeThreadTurn(ctx, events, threadTurnOutput{
		agentID:            agentID,
		threadID:           threadID,
		sessionKey:         sessionKey,
		payload:            payload,
		agentModel:         agentModel,
		agentEffort:        agentEffort,
		replyMessageID:     replyMessageID,
		attachmentStageDir: attachmentStageDir,
		attachmentWatcher:  attachmentWatcher,
		firstUserMessage:   firstUserMessage,
	})
}

// threadFinalizeHook is a test seam called after attachment scan ("scanned")
// and after auto-titling ("titled").
var threadFinalizeHook func(stage string)

type threadTurnOutput struct {
	agentID, threadID, sessionKey string
	payload                       string
	agentModel, agentEffort       string
	replyMessageID                string
	attachmentStageDir            string
	attachmentWatcher             *attachWatcher
	firstUserMessage              string
}

func (m *ThreadManager) consumeThreadTurn(ctx context.Context, events <-chan ChatEvent, o threadTurnOutput) {
	agentID, threadID, sessionKey, payload := o.agentID, o.threadID, o.sessionKey, o.payload
	agentModel, agentEffort := o.agentModel, o.agentEffort
	replyMessageID, attachmentStageDir := o.replyMessageID, o.attachmentStageDir
	attachmentWatcher, firstUserMessage := o.attachmentWatcher, o.firstUserMessage
	var reply strings.Builder
	var doneText string
	var streamErr string
	var usage *Usage
	var thinking string
	var toolUses []ToolUse
	var replyAttachments []MessageAttachment
	var attachmentClaims []ChatEvent
	var backgroundPending int
	var steeredIntoBackground bool
	attachmentClaimsFinished := false
	finishAttachmentClaims := func(accepted bool) {
		if attachmentClaimsFinished {
			return
		}
		attachmentClaimsFinished = true
		for i := range attachmentClaims {
			attachmentClaims[i].FinishAttachmentOwnership(accepted)
		}
	}
	defer func() { finishAttachmentClaims(false) }()
	for ev := range events {
		if ev.ParentToolUseID != "" {
			switch ev.Type {
			case "tool_use":
				m.appendThreadLiveChildToolUse(threadID, ev.ParentToolUseID, ToolUse{ID: ev.ToolUseID, Name: ev.ToolName, Input: ev.ToolInput})
			case "tool_result":
				m.setThreadLiveChildToolOutput(threadID, ev.ParentToolUseID, ev.ToolUseID, ev.ToolName, ev.ToolOutput)
			case "text":
				m.appendThreadLiveChildText(threadID, ev.ParentToolUseID, ev.Delta)
			}
			continue
		}
		switch ev.Type {
		case "status":
			m.updateThreadLiveStatus(threadID, ev.Status)
		case "thinking":
			m.appendThreadLiveThinking(threadID, ev.Delta)
		case "tool_use":
			m.appendThreadLiveToolUse(threadID, ToolUse{ID: ev.ToolUseID, Name: ev.ToolName, Input: ev.ToolInput})
		case "tool_result":
			m.setThreadLiveToolOutput(threadID, ev.ToolUseID, ev.ToolName, ev.ToolOutput)
		case "text":
			reply.WriteString(ev.Delta)
			m.appendThreadLiveText(threadID, ev.Delta)
		case "attachment":
			if !ev.BeginAttachmentOwnership() {
				continue
			}
			replyAttachments = append(replyAttachments, ev.Attachments...)
			attachmentClaims = append(attachmentClaims, ev)
		case "done":
			if ev.Message != nil && ev.Message.Content != "" {
				doneText = ev.Message.Content
			}
			if ev.Usage != nil {
				usage = ev.Usage
			} else if ev.Message != nil && ev.Message.Usage != nil {
				usage = ev.Message.Usage
			}
			if ev.Message != nil {
				thinking = ev.Message.Thinking
				toolUses = ev.Message.ToolUses
			}
			backgroundPending = ev.BackgroundTasksPending
			steeredIntoBackground = ev.SteeredIntoBackground
		case "error":
			if streamErr == "" {
				streamErr = ev.ErrorMessage
			}
		}
	}
	if attachmentWatcher != nil {
		replyAttachments = append(replyAttachments, attachmentWatcher.StopAndDrain()...)
	}
	text := strings.TrimSpace(doneText)
	if text == "" {
		text = strings.TrimSpace(reply.String())
	}
	_, snap := m.ThreadLive(threadID)
	if thinking == "" {
		thinking = snap.Thinking
	}
	if len(toolUses) == 0 {
		toolUses = snap.ToolUses
	}
	m.threadCancelMu.Lock()
	stopped := m.threadStopped[threadID]
	delete(m.threadCancels, threadID)
	delete(m.threadStopped, threadID)
	m.threadCancelMu.Unlock()
	if stopped && backgroundPending == 0 && m.agentMgr != nil {
		backgroundPending = m.agentMgr.keyedBackgroundPending(agentID, sessionKey)
	}

	if steeredIntoBackground && streamErr == "" {
		m.agentMgr.deleteIngestedAttachments(replyAttachments)
		return
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		if !stopped {
			m.agentMgr.deleteIngestedAttachments(replyAttachments)
			if stageDir, ok := safeStageDirAt(agentID, attachmentStageDir, m.logger); ok {
				_ = os.RemoveAll(stageDir)
			}
			return
		}
		streamErr = ""
	}

	archiveCtx, archiveCancel := context.WithCancel(context.Background())
	m.mu.Lock()
	_, liveErr := m.liveThreadLocked(threadID)
	if liveErr == nil {
		m.threadCancelMu.Lock()
		m.threadFinalizeCancels[threadID] = archiveCancel
		m.threadCancelMu.Unlock()
	}
	m.mu.Unlock()
	if liveErr != nil {
		archiveCancel()
		m.agentMgr.deleteIngestedAttachments(replyAttachments)
		if stageDir, ok := safeStageDirAt(agentID, attachmentStageDir, m.logger); ok {
			_ = os.RemoveAll(stageDir)
		}
		return
	}
	if attachmentWatcher != nil {
		scanCtx, scanCancel := context.WithTimeout(archiveCtx, attachScanCeiling)
		replyAttachments = append(replyAttachments,
			m.agentMgr.scanAndIngestAttachmentsFromDirReserved(scanCtx, agentID, replyMessageID, attachmentStageDir, replyAttachments)...)
		scanCancel()
	}
	if threadFinalizeHook != nil {
		threadFinalizeHook("scanned")
	}
	if stageDir, ok := safeStageDirAt(agentID, attachmentStageDir, m.logger); ok {
		_ = os.RemoveAll(stageDir)
	}
	m.threadCancelMu.Lock()
	delete(m.threadFinalizeCancels, threadID)
	archiveCancelled := archiveCtx.Err() != nil
	m.threadCancelMu.Unlock()
	archiveCancel()

	lifecycleCancelled := func() bool { return !stopped && ctx.Err() != nil }
	if archiveCancelled || lifecycleCancelled() {
		m.agentMgr.deleteIngestedAttachments(replyAttachments)
		if stageDir, ok := safeStageDirAt(agentID, attachmentStageDir, m.logger); ok {
			_ = os.RemoveAll(stageDir)
		}
		return
	}
	if streamErr != "" {
		if text != "" || thinking != "" || len(toolUses) > 0 || len(replyAttachments) > 0 {
			if _, err := m.postThreadReplyWithAttachments(threadID, agentID, text, agentModel, agentEffort, usage, thinking, toolUses, true, replyMessageID, replyAttachments, func() { finishAttachmentClaims(true) }); err != nil {
				m.logger.Warn("failed to post partial thread reply", "thread", threadID, "agent", agentID, "err", err)
			}
		}
		m.handleThreadTurnError(threadID, agentID, payload, errors.New(streamErr))
		return
	}
	if text == "" && thinking == "" && len(toolUses) == 0 && len(replyAttachments) == 0 && !stopped && backgroundPending == 0 {
		return
	}
	if firstUserMessage != "" {
		m.maybeAutoTitleThread(threadID, agentID, firstUserMessage)
	}
	if backgroundPending > 0 {
		note := threadBackgroundPendingNote(backgroundPending)
		if stopped {
			note = threadStoppedBackgroundNote(backgroundPending)
		}
		text = strings.TrimSpace(text + "\n\n" + note)
	}
	if threadFinalizeHook != nil {
		threadFinalizeHook("titled")
	}
	if lifecycleCancelled() {
		m.agentMgr.deleteIngestedAttachments(replyAttachments)
		return
	}
	posted, err := m.postThreadReplyWithAttachments(threadID, agentID, text, agentModel, agentEffort, usage, thinking, toolUses, stopped, replyMessageID, replyAttachments, func() { finishAttachmentClaims(true) })
	if err != nil {
		m.logger.Warn("failed to post thread reply", "thread", threadID, "agent", agentID, "err", err)
		return
	}
	if !stopped {
		m.notifyThreadReply(agentID, threadID, posted)
	}
}

func (m *ThreadManager) notifyThreadReply(agentID, threadID string, msg *ThreadMessage) {
	hook := m.OnThreadReply
	if hook == nil || msg == nil {
		return
	}
	msgCopy := *msg
	go hook(agentID, threadID, &msgCopy)
}

func (m *ThreadManager) renderThreadPayload(threadName string, msg *ThreadMessage) string {
	var b strings.Builder
	safeSender := strings.TrimSpace(sanitizeHeaderField(msg.AgentName))
	if safeSender == "" {
		safeSender = "the operator"
	}
	fmt.Fprintf(&b, "[Thread: %s] Message from %s (human operator):\n", sanitizeHeaderField(threadName), safeSender)
	b.WriteString(msg.Content)
	return b.String()
}

func renderThreadHistoryText(msg *ThreadMessage) string {
	if msg == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(msg.Content)
	for _, a := range msg.Attachments {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "📎 %s (%s)",
			sanitizeHeaderField(a.Name),
			sanitizeHeaderField(a.Mime))
	}
	text := b.String()
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}

func (m *ThreadManager) threadConversationSnapshot(ctx context.Context, threadID, triggerMessageID, agentID string) ([]chathistory.HistoryMessage, error) {
	m.mu.Lock()
	headID := m.latestMsgID[threadID]
	queued := m.threadQueuedSnapshot(threadID)
	m.mu.Unlock()
	if headID == "" {
		return []chathistory.HistoryMessage{}, nil
	}
	msgs, err := loadThreadMessagesThroughContext(ctx, threadID, chathistory.DefaultMaxMessages+len(queued), headID)
	if err != nil {
		return nil, err
	}
	out := make([]chathistory.HistoryMessage, 0, len(msgs))
	for _, msg := range msgs {
		text := renderThreadHistoryText(msg)
		if text == "" {
			continue
		}
		if msg.ID != triggerMessageID {
			if _, isLaterQueuedTurn := queued[msg.ID]; isLaterQueuedTurn {
				continue
			}
		}
		uid := msg.AgentID
		if uid == "" {
			uid = "system"
		}
		out = append(out, chathistory.HistoryMessage{
			Platform: "kojo-thread", ChannelID: threadID, ThreadID: threadID,
			MessageID: msg.ID, UserID: uid, UserName: msg.AgentName,
			Text: text, Timestamp: msg.Timestamp,
			IsBot: uid != UserSenderID,
		})
	}
	if len(out) > chathistory.DefaultMaxMessages {
		out = out[len(out)-chathistory.DefaultMaxMessages:]
	}
	return out, nil
}

func (m *ThreadManager) postThreadReply(threadID, agentID, content, model, effort string, usage *Usage, thinking string, toolUses []ToolUse, interrupted bool) (*ThreadMessage, error) {
	return m.postThreadReplyWithAttachments(threadID, agentID, content, model, effort, usage, thinking, toolUses, interrupted, "", nil, nil)
}

// AppendAssistantReport appends an assistant-authored completion report to an
// existing thread owned by agentID without launching a new LLM turn.
func (m *ThreadManager) AppendAssistantReport(threadID, agentID, content string) (*ThreadMessage, error) {
	a, ok := m.lookupAgent(agentID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAgentNotFound, agentID)
	}
	if a.Archived {
		return nil, fmt.Errorf("%w: %s", ErrAgentArchived, agentID)
	}
	m.mu.Lock()
	th, err := m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if th.AgentID != agentID {
		m.mu.Unlock()
		return nil, ErrThreadNotOwned
	}
	m.mu.Unlock()

	msg, err := m.postThreadReply(threadID, agentID, content, a.Model, a.Effort, nil, "", nil, false)
	if err != nil {
		return nil, err
	}
	if m.OnThreadReply != nil {
		cp := *msg
		go m.OnThreadReply(agentID, threadID, &cp)
	}
	return msg, nil
}

// CreateReportThread creates a new WebUI thread for agentID, sets its title,
// and appends an assistant-authored completion report without starting a turn.
func (m *ThreadManager) CreateReportThread(ctx context.Context, agentID, title, content string) (*Thread, *ThreadMessage, error) {
	th, err := m.Create(agentID)
	if err != nil {
		return nil, nil, err
	}
	finalTitle := strings.TrimSpace(sanitizeHeaderField(title))
	if finalTitle == "" {
		finalTitle = deriveReportThreadTitle(content)
	}
	if renamed, _, rerr := m.Rename(ctx, th.ID, finalTitle, ""); rerr == nil && renamed != nil {
		th = renamed
	}
	msg, err := m.AppendAssistantReport(th.ID, agentID, content)
	if err != nil {
		_ = m.Delete(th.ID)
		return nil, nil, err
	}
	return th, msg, nil
}

func deriveReportThreadTitle(content string) string {
	for _, line := range strings.Split(content, "\n") {
		s := strings.TrimSpace(strings.TrimLeft(line, "#*-• "))
		if s == "" {
			continue
		}
		runes := []rune(s)
		if len(runes) > 40 {
			return string(runes[:40]) + "…"
		}
		return s
	}
	return "報告"
}

func (m *ThreadManager) postThreadReplyWithAttachments(threadID, agentID, content, model, effort string, usage *Usage, thinking string, toolUses []ToolUse, interrupted bool, messageID string, attachments []MessageAttachment, onPersisted func()) (*ThreadMessage, error) {
	var senderName string
	if a, ok := m.lookupAgent(agentID); ok {
		senderName = a.Name
	}
	m.mu.Lock()
	th, err := m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		m.agentMgr.deleteIngestedAttachments(attachments)
		return nil, err
	}
	msg := newThreadMessage(agentID, senderName, content, attachments)
	if messageID != "" {
		msg.ID = messageID
	}
	msg.Usage = usage
	msg.Thinking = thinking
	msg.ToolUses = toolUses
	msg.Model = model
	msg.Effort = effort
	msg.Interrupted = interrupted
	if err := appendThreadMessage(threadID, msg); err != nil {
		m.mu.Unlock()
		m.agentMgr.deleteIngestedAttachments(attachments)
		return nil, fmt.Errorf("store message: %w", err)
	}
	m.latestMsgID[threadID] = msg.ID
	th.UpdatedAt = time.Now().Format(time.RFC3339)
	updatedAt := th.UpdatedAt
	m.mu.Unlock()
	if onPersisted != nil {
		onPersisted()
	}
	m.touchStore(threadID, updatedAt)
	return msg, nil
}

func (m *ThreadManager) handleThreadTurnError(threadID, agentID, payload string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	m.logger.Warn("thread turn failed", "thread", threadID, "agent", agentID, "err", err)
	if _, perr := m.postThreadReply(threadID, agentID, "⚠️ Thread reply failed: "+err.Error(), "", "", nil, "", nil, false); perr != nil {
		m.logger.Warn("failed to post thread failure notice", "thread", threadID, "agent", agentID, "err", perr)
	}
}

const threadTitleMaxLen = 40

func (m *ThreadManager) maybeAutoTitleThread(threadID, agentID, firstUserMessage string) {
	title := deriveThreadTitle(firstUserMessage)
	if title == "" {
		return
	}
	agentName := ""
	if a, ok := m.lookupAgent(agentID); ok {
		agentName = a.Name
	}

	m.mu.Lock()
	th, err := m.liveThreadLocked(threadID)
	if err != nil {
		m.mu.Unlock()
		return
	}
	isDefault := th.Name == DefaultThreadName || (agentName != "" && th.Name == agentName)
	if !isDefault || title == th.Name {
		m.mu.Unlock()
		return
	}
	if db := getGlobalStore(); db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, uerr := db.UpdateThread(ctx, threadID, "", func(r *store.ThreadRecord) error {
			r.Name = title
			return nil
		})
		cancel()
		if uerr != nil {
			m.mu.Unlock()
			m.logger.Warn("failed to persist thread auto-title", "thread", threadID, "err", uerr)
			return
		}
	}
	th.Name = title
	th.UpdatedAt = time.Now().Format(time.RFC3339)
	m.mu.Unlock()
	m.logger.Info("thread auto-titled", "thread", threadID, "title", title)
}

func deriveThreadTitle(content string) string {
	line := ""
	for _, l := range strings.Split(content, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			line = t
			break
		}
	}
	if line == "" {
		return ""
	}
	line = strings.Join(strings.Fields(line), " ")
	runes := []rune(line)
	if len(runes) > threadTitleMaxLen {
		return strings.TrimSpace(string(runes[:threadTitleMaxLen])) + "…"
	}
	return line
}

func (m *ThreadManager) cancelThreadTurn(threadID string) {
	m.threadCancelMu.Lock()
	if cancel := m.threadCancels[threadID]; cancel != nil {
		cancel(KojoStop(keyedThreadDeletedReason))
	}
	if cancel := m.threadFinalizeCancels[threadID]; cancel != nil {
		cancel()
	}
	m.threadCancelMu.Unlock()
}

// StopTurn aborts the in-flight thread turn on the operator's behalf,
// preserving partial output as an interrupted reply.
func (m *ThreadManager) StopTurn(threadID string) bool {
	m.threadCancelMu.Lock()
	defer m.threadCancelMu.Unlock()
	cancel := m.threadCancels[threadID]
	if cancel == nil {
		return false
	}
	m.threadStopped[threadID] = true
	cancel(UserStop())
	return true
}

// UnreadInfo returns the number of messages strictly newer than the effective
// read cursor (furthest of afterID and the server-persisted read cursor).
func (m *ThreadManager) UnreadInfo(threadID, afterID string, limit int) (count int, hasMore bool, err error) {
	m.mu.Lock()
	_, ok := m.threads[threadID]
	m.mu.Unlock()
	if !ok {
		return 0, false, fmt.Errorf("%w: %s", ErrThreadNotFound, threadID)
	}
	if limit <= 0 {
		limit = 200
	}
	db := getGlobalStore()
	if db == nil {
		return 0, false, errStoreNotReady
	}
	var afterSeq int64
	var haveSeq bool
	if afterID != "" {
		ctx, cancel := transcriptCtx()
		s, found, serr := db.ThreadMessageSeq(ctx, threadID, afterID)
		cancel()
		if serr != nil {
			return 0, false, serr
		}
		if found {
			afterSeq, haveSeq = s, true
		}
	}
	ctx, cancel := transcriptCtx()
	ps, pok, perr := db.GetThreadReadCursor(ctx, threadID)
	cancel()
	if perr == nil && pok && ps > afterSeq {
		afterSeq, haveSeq = ps, true
	}

	var msgs []*ThreadMessage
	var more bool
	if haveSeq {
		msgs, more, err = loadThreadMessagesAfterSeq(threadID, afterSeq, limit)
	} else {
		msgs, more, err = loadThreadMessagesAfter(threadID, afterID, limit)
	}
	if err != nil {
		return 0, false, err
	}
	return len(msgs), more, nil
}

// MarkRead persists the operator's read cursor for threadID at messageID.
func (m *ThreadManager) MarkRead(threadID, messageID string) error {
	m.mu.Lock()
	_, ok := m.threads[threadID]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrThreadNotFound, threadID)
	}
	if messageID == "" {
		return nil
	}
	db := getGlobalStore()
	if db == nil {
		return errStoreNotReady
	}
	ctx, cancel := transcriptCtx()
	defer cancel()
	seq, found, err := db.ThreadMessageSeq(ctx, threadID, messageID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	return db.SetThreadReadCursor(ctx, threadID, seq)
}
