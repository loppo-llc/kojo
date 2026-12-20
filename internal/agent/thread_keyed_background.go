package agent

import (
	"context"
	"fmt"
)

func threadBackgroundPendingNote(n int) string {
	return fmt.Sprintf("_バックグラウンド処理 %d件 実行中。完了したらこのスレッドで続きを投稿します_", n)
}

func threadStoppedBackgroundNote(n int) string {
	return fmt.Sprintf("_バックグラウンド処理 %d件 は継続中です。完了したらこのスレッドで続きを投稿します（止めるにはエージェントに停止を依頼してください）_", n)
}

func threadBackgroundAbandonedNote(pending int, reason string) string {
	switch reason {
	case KeyedStopRequestedReason:
		return fmt.Sprintf("_バックグラウンド処理 %d件 を停止しました（エージェントの依頼）_", pending)
	case KeyedUserStopReason:
		return fmt.Sprintf("_バックグラウンド処理 %d件 を停止しました（ユーザーの依頼）_", pending)
	}
	msg := fmt.Sprintf("_バックグラウンド処理 %d件 が完了前に終了しました", pending)
	if reason != "" {
		msg += "（" + reason + "）"
	}
	return msg + "。必要なら改めて依頼してください_"
}

// liveAgentThreadBySessionKey resolves a live thread matching sessionKey and
// belonging to agentID. Supports both "thread:<id>" and migrated "groupdm:<id>".
func (m *ThreadManager) liveAgentThreadBySessionKey(sessionKey, agentID string) (threadID string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, exists := m.bySessionKey[sessionKey]
	if !exists {
		return "", false
	}
	th, err := m.liveThreadLocked(id)
	if err != nil || th.AgentID != agentID {
		return "", false
	}
	return th.ID, true
}

func (m *ThreadManager) liveAgentThread(threadID, agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, err := m.liveThreadLocked(threadID)
	return err == nil && th.AgentID == agentID
}

// HandleKeyedBackgroundTurn implements KeyedBackgroundHandler for WebUI threads.
func (m *ThreadManager) HandleKeyedBackgroundTurn(agentID, sessionKey string, events <-chan ChatEvent, cancel context.CancelCauseFunc) {
	m.handleKeyedBackgroundTurnCtx(context.Background(), agentID, sessionKey, events, cancel)
}

func (m *ThreadManager) handleKeyedBackgroundTurnCtx(parent context.Context, agentID, sessionKey string, events <-chan ChatEvent, cancel context.CancelCauseFunc) {
	defer func() {
		for range events {
		}
	}()
	abort := func(cause error) {
		if cancel != nil {
			cancel(cause)
		}
	}
	threadID, ok := m.liveAgentThreadBySessionKey(sessionKey, agentID)
	if !ok {
		abort(KojoStop(keyedThreadDeletedReason))
		return
	}
	m.runKeyedBackgroundTurn(parent, agentID, threadID, sessionKey, events, abort, generateThreadMessageID(), false)
}

func (m *ThreadManager) deliverRemoteKeyedBackgroundTurn(agentID, sessionKey string, open RemoteKeyedTurnOpener) error {
	threadID, ok := m.liveAgentThreadBySessionKey(sessionKey, agentID)
	if !ok {
		return ErrNoKeyedBackgroundSurface
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	replyMessageID := generateThreadMessageID()
	events, err := open(ctx, threadID, replyMessageID)
	if err != nil {
		return err
	}
	defer func() {
		for range events {
		}
	}()
	m.runKeyedBackgroundTurn(context.Background(), agentID, threadID, sessionKey, events, cancel, replyMessageID, true)
	return nil
}

func (m *ThreadManager) runKeyedBackgroundTurn(parent context.Context, agentID, threadID, sessionKey string, events <-chan ChatEvent, abort context.CancelCauseFunc, replyMessageID string, holderCapture bool) {
	staleAtArrival := m.threadFreshSessionPending(threadID)
	reservation := m.threadTurns.Reserve(threadID)
	defer reservation.Release()
	reservation.Wait()
	if !m.liveAgentThread(threadID, agentID) {
		abort(KojoStop(keyedThreadDeletedReason))
		return
	}
	if staleAtArrival || m.threadFreshSessionPending(threadID) {
		abort(KojoStop(keyedThreadRewoundReason))
		return
	}

	if parent.Err() != nil {
		abort(context.Cause(parent))
		return
	}
	ctx, ctxCancel := context.WithCancel(parent)
	defer ctxCancel()
	m.threadCancelMu.Lock()
	m.threadCancels[threadID] = func(cause error) {
		ctxCancel()
		abort(cause)
	}
	delete(m.threadStopped, threadID)
	m.threadCancelMu.Unlock()
	defer func() {
		m.threadCancelMu.Lock()
		delete(m.threadCancels, threadID)
		delete(m.threadStopped, threadID)
		m.threadCancelMu.Unlock()
	}()

	var agentModel, agentEffort string
	if a, ok := m.lookupAgent(agentID); ok {
		agentModel = a.Model
		agentEffort = a.Effort
	}
	m.startThreadLive(threadID, agentModel, agentEffort)
	defer m.endThreadLive(threadID)

	attachmentStageDir := threadAttachmentStageDir(agentID, threadID)
	var attachmentWatcher *attachWatcher
	if !holderCapture {
		attachmentWatcher = m.agentMgr.watchAndStreamAttachmentsFromDir(ctx, agentID, replyMessageID, attachmentStageDir)
	}
	m.consumeThreadTurn(ctx, events, threadTurnOutput{
		agentID:            agentID,
		threadID:           threadID,
		sessionKey:         sessionKey,
		payload:            "[background task notification]",
		agentModel:         agentModel,
		agentEffort:        agentEffort,
		replyMessageID:     replyMessageID,
		attachmentStageDir: attachmentStageDir,
		attachmentWatcher:  attachmentWatcher,
	})
}

// KeyedBackgroundTasksAbandoned implements KeyedBackgroundHandler.
func (m *ThreadManager) KeyedBackgroundTasksAbandoned(agentID, sessionKey string, pending int, reason string) {
	threadID, ok := m.liveAgentThreadBySessionKey(sessionKey, agentID)
	if !ok || pending <= 0 {
		return
	}
	reservation := m.threadTurns.Reserve(threadID)
	defer reservation.Release()
	reservation.Wait()
	if _, err := m.postThreadReply(threadID, agentID, threadBackgroundAbandonedNote(pending, reason), "", "", nil, "", nil, false); err != nil {
		m.logger.Warn("failed to post thread background abandoned notice", "thread", threadID, "agent", agentID, "err", err)
	}
}
