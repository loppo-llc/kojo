package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/blob"
)

func setupThreadTest(t *testing.T) (*ThreadManager, *Manager) {
	t.Helper()
	_, mgr := setupGroupDMTest(t)
	tm := NewThreadManager(mgr, mgr.logger)
	mgr.SetThreadManager(tm)
	return tm, mgr
}

type threadStub struct {
	mu            sync.Mutex
	calls         []OneShotOpts
	messages      []string
	reply         string
	active        int32
	maxConcurrent int32
	blockUntilCtx bool
	turnDelay     time.Duration
}

func (s *threadStub) callCount() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.calls) }
func (s *threadStub) lastOpts() OneShotOpts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[len(s.calls)-1]
}
func (s *threadStub) lastMessage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.messages[len(s.messages)-1]
}

func (s *threadStub) fn(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
	n := atomic.AddInt32(&s.active, 1)
	for {
		cur := atomic.LoadInt32(&s.maxConcurrent)
		if n <= cur || atomic.CompareAndSwapInt32(&s.maxConcurrent, cur, n) {
			break
		}
	}
	s.mu.Lock()
	s.calls = append(s.calls, opts)
	s.messages = append(s.messages, userMessage)
	reply := s.reply
	s.mu.Unlock()

	if s.blockUntilCtx {
		<-ctx.Done()
	} else if s.turnDelay > 0 {
		time.Sleep(s.turnDelay)
	}
	atomic.AddInt32(&s.active, -1)

	ch := make(chan ChatEvent, 2)
	if reply != "" && ctx.Err() == nil {
		ch <- ChatEvent{Type: "text", Delta: reply}
	}
	close(ch)
	return ch, nil
}

func waitForThreadMessage(t *testing.T, tm *ThreadManager, threadID, want string) *ThreadMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _, _, err := tm.Messages(threadID, 50, "")
		if err == nil {
			for _, msg := range msgs {
				if msg.Content == want {
					return msg
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("message %q never appeared in thread %s", want, threadID)
	return nil
}

func TestThreadPost_RunsOneShotAndNeverAppearsInGroupsForAgent(t *testing.T) {
	gdm, mgr := setupGroupDMTest(t)
	mgr.SetGroupDMManager(gdm)
	tm := NewThreadManager(mgr, mgr.logger)
	mgr.SetThreadManager(tm)

	stub := &threadStub{reply: "pong"}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if groups := gdm.GroupsForAgent("ag_alice"); len(groups) != 0 {
		t.Fatalf("GroupsForAgent leaked thread: %+v", groups)
	}

	prior := newThreadMessage("ag_alice", "Alice", "prior answer", nil)
	if err := appendThreadMessage(th.ID, prior); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}

	reply := waitForThreadMessage(t, tm, th.ID, "pong")
	if reply.AgentID != "ag_alice" {
		t.Errorf("reply author = %q, want ag_alice", reply.AgentID)
	}
	if got := stub.lastOpts().SessionKey; got != th.SessionKey {
		t.Errorf("SessionKey = %q, want %q", got, th.SessionKey)
	}
	if got := stub.lastOpts().History; len(got) != 1 || got[0].Text != "prior answer" || !got[0].IsBot {
		t.Errorf("History = %+v, want prior agent answer only", got)
	}
}

func TestThreadPost_ForwardsInputAttachmentsToOneShot(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "received"}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(sourcePath, []byte("report contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	attachments := []MessageAttachment{{
		Path: sourcePath, Name: "report.pdf", Mime: "application/pdf", Size: 15, PeerID: "hub",
	}}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "inspect this", attachments); err != nil {
		t.Fatal(err)
	}
	waitForThreadMessage(t, tm, th.ID, "received")

	got := stub.lastOpts().Attachments
	if len(got) != 1 || got[0] != attachments[0] {
		t.Fatalf("one-shot attachments = %+v, want %+v", got, attachments)
	}
	if strings.Contains(stub.lastMessage(), sourcePath) {
		t.Fatalf("live payload leaked Hub-local attachment path: %q", stub.lastMessage())
	}
}

func TestThreadConversationHistory_KeepsAttachmentOnlyMessage(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	msg := newThreadMessage(UserSenderID, "User", "", []MessageAttachment{{
		Path: "kojo://global/threads/" + th.ID + "/input/design.png",
		Name: "design.png", Mime: "image/png", Size: 123,
	}})
	if err := appendThreadMessage(th.ID, msg); err != nil {
		t.Fatal(err)
	}
	tm.latestMsgID[th.ID] = msg.ID

	history, err := tm.threadConversationSnapshot(context.Background(), th.ID, msg.ID, "ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].MessageID != msg.ID ||
		!strings.Contains(history[0].Text, "design.png") || !strings.Contains(history[0].Text, "image/png") {
		t.Fatalf("attachment-only history = %+v", history)
	}
}

func TestThreadConversationHistory_PreservesContentWhitespace(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	content := "    indented code  \nnext line  "
	msg := newThreadMessage(UserSenderID, "User", content, nil)
	if err := appendThreadMessage(th.ID, msg); err != nil {
		t.Fatal(err)
	}
	tm.latestMsgID[th.ID] = msg.ID
	history, err := tm.threadConversationSnapshot(context.Background(), th.ID, msg.ID, "ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Text != content {
		t.Fatalf("history text = %q, want exact %q", history[0].Text, content)
	}
}

func TestThreadConversationHistory_StopsBeforeTriggeringMessage(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	prior := newThreadMessage("ag_alice", "Alice", "prior", nil)
	current := newThreadMessage(UserSenderID, "User", "current", nil)
	future := newThreadMessage(UserSenderID, "User", "future", nil)
	for _, msg := range []*ThreadMessage{prior, current, future} {
		if err := appendThreadMessage(th.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	tm.latestMsgID[th.ID] = future.ID
	tm.registerThreadQueued(th.ID, current.ID)
	tm.registerThreadQueued(th.ID, future.ID)

	history, err := tm.threadConversationSnapshot(context.Background(), th.ID, current.ID, "ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	filtered := history[:0]
	for _, msg := range history {
		if msg.MessageID != current.ID {
			filtered = append(filtered, msg)
		}
	}
	history = filtered
	if len(history) != 1 || history[0].MessageID != prior.ID || history[0].Text != "prior" {
		t.Fatalf("history = %+v, want only the message before the trigger", history)
	}
}

func TestThreadConversationHistory_StopsThroughArrivalTrigger(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	prior := newThreadMessage("ag_alice", "Alice", "prior", nil)
	current := newThreadMessage(UserSenderID, "User", "current", nil)
	future := newThreadMessage(UserSenderID, "User", "future", nil)
	steer := newThreadMessage(UserSenderID, "User", "steer current turn", nil)
	latePriorReply := newThreadMessage("ag_alice", "Alice", "reply to prior", nil)
	for _, msg := range []*ThreadMessage{prior, current, future, steer, latePriorReply} {
		if err := appendThreadMessage(th.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	tm.latestMsgID[th.ID] = latePriorReply.ID
	tm.registerThreadQueued(th.ID, current.ID)
	tm.registerThreadQueued(th.ID, future.ID)

	history, err := tm.threadConversationSnapshot(context.Background(), th.ID, current.ID, "ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 4 || history[0].MessageID != prior.ID || history[1].MessageID != current.ID || history[2].MessageID != steer.ID || history[3].MessageID != latePriorReply.ID {
		t.Fatalf("history = %+v, want prior, trigger, steer, and preceding-turn reply but not future queued post", history)
	}
}

func TestThreadPost_AttachesStagedFile(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	mgr.blobStore = newWiredBlob(t)

	const body = "thread attachment body"
	stub := &threadStub{reply: "attached"}
	stubFn := stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	stageDir := threadAttachmentStageDir("ag_alice", th.ID)
	tm.oneShot = func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		if err := os.MkdirAll(stageDir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(stageDir, "report.xlsx"), []byte(body), 0o644); err != nil {
			return nil, err
		}
		return stubFn(ctx, agentID, userMessage, opts)
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "make a report", nil); err != nil {
		t.Fatal(err)
	}

	reply := waitForThreadMessage(t, tm, th.ID, "attached")
	if len(reply.Attachments) != 1 {
		t.Fatalf("reply attachments = %d, want 1", len(reply.Attachments))
	}
	att := reply.Attachments[0]
	if att.Name != "report.xlsx" {
		t.Errorf("attachment name = %q, want report.xlsx", att.Name)
	}
	wantPath := "kojo://global/agents/ag_alice/attach/" + reply.ID + "/report.xlsx"
	if att.Path != wantPath {
		t.Errorf("attachment path = %q, want %q", att.Path, wantPath)
	}

	r, _, err := mgr.blobStore.Open(blob.ScopeGlobal, "agents/ag_alice/attach/"+reply.ID+"/report.xlsx")
	if err != nil {
		t.Fatalf("open attachment blob: %v", err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read attachment blob: %v", err)
	}
	if string(got) != body {
		t.Errorf("attachment body = %q, want %q", got, body)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "report.xlsx")); !os.IsNotExist(err) {
		t.Errorf("staged file still exists after reply: %v", err)
	}
	opts := stub.lastOpts()
	if !opts.DisableKojoAttachmentInstructions {
		t.Error("thread one-shot must hide the shared .kojo/attach instructions")
	}
	if !strings.Contains(opts.SystemPromptExtra, stageDir) {
		t.Errorf("thread prompt does not contain isolated stage dir %q", stageDir)
	}
}

func TestThreadPost_NoAttachmentRemovesStageDir(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	mgr.blobStore = newWiredBlob(t)
	stub := &threadStub{reply: "no file"}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "plain reply", nil); err != nil {
		t.Fatal(err)
	}
	waitForThreadMessage(t, tm, th.ID, "no file")
	stageDir := threadAttachmentStageDir("ag_alice", th.ID)
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Errorf("empty thread stage dir still exists: %v", err)
	}
}

func TestParallelThreadPosts_IsolateStagedFiles(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	mgr.blobStore = newWiredBlob(t)

	th1, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	th2, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	var started atomic.Int32
	var releaseOnce sync.Once
	release := make(chan struct{})
	tm.oneShot = func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		threadID, _ := ParseWebUIThreadSessionKey(opts.SessionKey)
		stageDir := threadAttachmentStageDir(agentID, threadID)
		if err := os.MkdirAll(stageDir, 0o755); err != nil {
			return nil, err
		}
		name := threadID + ".txt"
		if err := os.WriteFile(filepath.Join(stageDir, name), []byte(threadID), 0o644); err != nil {
			return nil, err
		}
		if started.Add(1) == 2 {
			releaseOnce.Do(func() { close(release) })
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "text", Delta: threadID}
		close(ch)
		return ch, nil
	}

	if _, err := tm.PostUserMessage(context.Background(), th1.ID, "first", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th2.ID, "second", nil); err != nil {
		t.Fatal(err)
	}

	for _, th := range []*Thread{th1, th2} {
		reply := waitForThreadMessage(t, tm, th.ID, th.ID)
		if len(reply.Attachments) != 1 {
			t.Fatalf("thread %s attachments = %d, want 1", th.ID, len(reply.Attachments))
		}
		wantName := th.ID + ".txt"
		if reply.Attachments[0].Name != wantName {
			t.Errorf("thread %s attachment = %q, want %q", th.ID, reply.Attachments[0].Name, wantName)
		}
		if !strings.Contains(reply.Attachments[0].Path, "/attach/"+reply.ID+"/"+wantName) {
			t.Errorf("thread %s attachment path mismatched reply ID: %q", th.ID, reply.Attachments[0].Path)
		}
	}
}

func TestThreadArchive_CancelsAttachmentFinalization(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	mgr.blobStore = newWiredBlob(t)

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	stageDir := threadAttachmentStageDir("ag_alice", th.ID)
	tm.oneShot = func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		if err := os.MkdirAll(stageDir, 0o755); err != nil {
			return nil, err
		}
		path := filepath.Join(stageDir, "large.bin")
		if err := os.WriteFile(path, []byte("body"), 0o644); err != nil {
			return nil, err
		}
		future := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, future, future); err != nil {
			return nil, err
		}
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "text", Delta: "done"}
		close(ch)
		return ch, nil
	}

	forwardStarted := make(chan string, 1)
	mgr.SetAttachmentForwarder(func(ctx context.Context, scope blob.Scope, path, sha string, r io.Reader, size int64) error {
		forwardStarted <- path
		<-ctx.Done()
		return ctx.Err()
	})

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "attach", nil); err != nil {
		t.Fatal(err)
	}
	var blobPath string
	select {
	case blobPath = <-forwardStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("attachment finalization did not start")
	}
	if err := tm.Delete(th.ID); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, err := mgr.blobStore.Head(blob.ScopeGlobal, blobPath)
		if errors.Is(err, blob.ErrNotFound) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("orphaned attachment blob still exists after archive: %s", blobPath)
}

func TestThreadPost_EmptyReplyPostsNothing(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: ""}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && stub.callCount() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Errorf("expected only the user message, got %d messages", len(msgs))
	}
}

func TestThreadTurn_ProceedsWhileMainChatBusy(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	stub := &threadStub{reply: "still-here"}
	tm.oneShot = stub.fn

	mgr.busyMu.Lock()
	mgr.busy["ag_alice"] = busyEntry{startedAt: time.Now()}
	mgr.busyMu.Unlock()

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}
	waitForThreadMessage(t, tm, th.ID, "still-here")
}

func TestThreadTurn_HasNoDeadline(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	hasDeadline := true
	done := make(chan struct{})
	tm.oneShot = func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		_, hasDeadline = ctx.Deadline()
		ch := make(chan ChatEvent)
		close(ch)
		close(done)
		return ch, nil
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}
	<-done
	if hasDeadline {
		t.Fatal("thread turn context has a deadline, want none")
	}
}

func TestThreadTurn_SerializesConcurrentPosts(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "ok", turnDelay: 80 * time.Millisecond}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "one", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "two", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && stub.callCount() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if stub.callCount() < 2 {
		t.Fatalf("expected 2 thread turns, got %d", stub.callCount())
	}
	if mc := atomic.LoadInt32(&stub.maxConcurrent); mc != 1 {
		t.Errorf("max concurrent thread turns = %d, want 1 (serialized)", mc)
	}
}

func TestArchiveThread_QueuedTurnBails(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{blockUntilCtx: true}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	sessionID := expectedClaudeSessionID("ag_alice", th.SessionKey, false)
	absDir, err := filepath.Abs(agentDir("ag_alice"))
	if err != nil {
		t.Fatal(err)
	}
	projectDir := claudeProjectDir(absDir)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(projectDir, sessionID+".jsonl")
	if err := os.WriteFile(sessionPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "one", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && stub.callCount() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if stub.callCount() != 1 {
		t.Fatalf("first turn never started, calls=%d", stub.callCount())
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "two", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	if err := tm.Delete(th.ID); err != nil {
		t.Fatal(err)
	}

	time.Sleep(200 * time.Millisecond)
	if got := stub.callCount(); got != 1 {
		t.Errorf("queued turn ran after archive: oneShot calls = %d, want 1", got)
	}
	if _, err := os.Stat(sessionPath); !os.IsNotExist(err) {
		t.Errorf("session file re-created (or not removed) after archive, stat err = %v", err)
	}
}

func TestArchiveThread_CancelsAndCleansSession(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{blockUntilCtx: true}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	sessionID := expectedClaudeSessionID("ag_alice", th.SessionKey, false)
	absDir, err := filepath.Abs(agentDir("ag_alice"))
	if err != nil {
		t.Fatal(err)
	}
	projectDir := claudeProjectDir(absDir)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(projectDir, sessionID+".jsonl")
	if err := os.WriteFile(sessionPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tm.threadCancelMu.Lock()
		_, running := tm.threadCancels[th.ID]
		tm.threadCancelMu.Unlock()
		if running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := tm.Delete(th.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(sessionPath); !os.IsNotExist(err) {
		t.Errorf("expected session file removed, stat err = %v", err)
	}
	drained := false
	for i := 0; i < 200; i++ {
		tm.threadCancelMu.Lock()
		_, running := tm.threadCancels[th.ID]
		tm.threadCancelMu.Unlock()
		if !running {
			drained = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !drained {
		t.Errorf("thread turn cancel entry did not drain after archive")
	}
}

func TestThreadTurn_FiresOnThreadReply(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "pong"}
	tm.oneShot = stub.fn
	type call struct {
		agentID, threadID, content string
	}
	got := make(chan call, 4)
	tm.OnThreadReply = func(agentID, threadID string, msg *ThreadMessage) {
		got <- call{agentID, threadID, msg.Content}
	}

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-got:
		if c.agentID != "ag_alice" || c.threadID != th.ID || c.content != "pong" {
			t.Errorf("OnThreadReply = %+v, want ag_alice/%s/pong", c, th.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OnThreadReply never fired")
	}
}

func TestThreadTurn_StopDoesNotFireOnThreadReply(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	var fired atomic.Int32
	tm.OnThreadReply = func(string, string, *ThreadMessage) { fired.Add(1) }
	started := make(chan struct{})
	tm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		ch := make(chan ChatEvent)
		go func() {
			defer close(ch)
			ch <- ChatEvent{Type: "text", Delta: "partial"}
			close(started)
			<-ctx.Done()
		}()
		return ch, nil
	})
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "q", nil); err != nil {
		t.Fatal(err)
	}
	<-started
	for i := 0; i < 500 && !tm.StopTurn(th.ID); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	waitForThreadMessage(t, tm, th.ID, "partial")
	time.Sleep(100 * time.Millisecond)
	if n := fired.Load(); n != 0 {
		t.Errorf("OnThreadReply fired %d times on operator stop, want 0", n)
	}
}

func TestThreadManager_Steer_NoActiveTurn(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.Steer(context.Background(), th.ID, "steer text"); !errors.Is(err, ErrAgentNotBusy) {
		t.Errorf("err = %v, want ErrAgentNotBusy", err)
	}
}

func TestThreadManager_ContinueThreadUsesSystemTurnAndFreshSession(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	trigger := newThreadMessage(UserSenderID, UserSenderName, "move now", nil)
	future := newThreadMessage(UserSenderID, UserSenderName, "later turn", nil)
	steer := newThreadMessage(UserSenderID, UserSenderName, "steer before arrival", nil)
	for _, msg := range []*ThreadMessage{trigger, future, steer} {
		if err := appendThreadMessage(th.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	tm.latestMsgID[th.ID] = steer.ID
	tm.registerThreadQueued(th.ID, trigger.ID)
	tm.registerThreadQueued(th.ID, future.ID)
	seen := make(chan OneShotOpts, 1)
	tm.SetOneShotForTesting(func(ctx context.Context, agentID, message string, opts OneShotOpts) (<-chan ChatEvent, error) {
		if agentID != "ag_alice" || !strings.Contains(message, "[system message]") || !strings.Contains(message, "arrived") {
			t.Errorf("turn = agent %q message %q", agentID, message)
		}
		seen <- opts
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "done", Message: &Message{Role: "assistant", Content: "continued"}}
		close(ch)
		return ch, nil
	})
	reservation := &threadHandoffReservation{
		manager: tm, agentID: "ag_alice", threadID: th.ID, sessionKey: th.SessionKey, threadName: th.Name,
		triggerMessageID: trigger.ID, reservation: tm.threadTurns.Reserve(th.ID),
	}
	tm.startThreadLive(th.ID, "", "")
	if err := reservation.Activate(context.Background(), "arrived", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case opts := <-seen:
		if opts.SessionKey != th.SessionKey || !opts.ForceFreshSession {
			t.Fatalf("opts = %#v", opts)
		}
		if len(opts.History) != 2 || opts.History[0].MessageID != trigger.ID || opts.History[1].MessageID != steer.ID {
			t.Fatalf("arrival history = %+v, want trigger and steer but not later queued turn", opts.History)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("continuation turn did not start")
	}
	waitForThreadMessage(t, tm, th.ID, "continued")
}

func TestThreadManager_HandoffArrivalSealsSourceSteers(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	trigger := newThreadMessage(UserSenderID, UserSenderName, "move now", nil)
	if err := appendThreadMessage(th.ID, trigger); err != nil {
		t.Fatal(err)
	}
	tm.latestMsgID[th.ID] = trigger.ID
	tm.startThreadLive(th.ID, "", "")

	source := tm.threadTurns.Reserve(th.ID)
	arrival := tm.threadTurns.Reserve(th.ID)
	done := make(chan struct{})
	tm.SetOneShotForTesting(func(context.Context, string, string, OneShotOpts) (<-chan ChatEvent, error) {
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "done", Message: &Message{Role: "assistant", Content: "continued"}}
		close(ch)
		close(done)
		return ch, nil
	})
	reservation := &threadHandoffReservation{
		manager: tm, agentID: "ag_alice", threadID: th.ID, sessionKey: th.SessionKey, threadName: th.Name,
		triggerMessageID: trigger.ID, reservation: arrival,
	}
	if err := reservation.Activate(context.Background(), "arrived", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.Steer(context.Background(), th.ID, "too late"); !errors.Is(err, ErrAgentNotBusy) {
		t.Fatalf("err = %v, want ErrAgentNotBusy after arrival snapshot", err)
	}
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range msgs {
		if msg.Content == "too late" {
			t.Fatal("sealed steer remained in transcript")
		}
	}
	tm.endThreadLive(th.ID)
	source.Release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("arrival did not run after source release")
	}
}

func TestThreadManager_Steer_InjectsWithoutNewTurn(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	var oneShotCalls int
	tm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		oneShotCalls++
		ch := make(chan ChatEvent)
		close(ch)
		return ch, nil
	})

	var steeredText string
	mgr.oneShotSteersMu.Lock()
	if mgr.oneShotSteers == nil {
		mgr.oneShotSteers = make(map[string]SteerFunc)
	}
	mgr.oneShotSteers[th.SessionKey] = func(text string) error {
		steeredText = text
		return nil
	}
	mgr.oneShotSteersMu.Unlock()

	tm.startThreadLive(th.ID, "", "")
	defer tm.endThreadLive(th.ID)

	msg, err := tm.Steer(context.Background(), th.ID, "steer this turn")
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if steeredText != "steer this turn" {
		t.Errorf("steered text = %q, want %q", steeredText, "steer this turn")
	}
	if msg.Content != "steer this turn" {
		t.Errorf("posted message content = %q, want %q", msg.Content, "steer this turn")
	}
	if oneShotCalls != 0 {
		t.Errorf("oneShotCalls = %d, want 0", oneShotCalls)
	}
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range msgs {
		if m.Content == "steer this turn" {
			found = true
		}
	}
	if !found {
		t.Error("steered message not found in thread transcript")
	}
}

func TestThreadManager_Steer_UnsupportedBackend(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	mgr.oneShotSteersMu.Lock()
	if mgr.oneShotSteers == nil {
		mgr.oneShotSteers = make(map[string]SteerFunc)
	}
	mgr.oneShotSteers[th.SessionKey] = nil
	mgr.oneShotSteersMu.Unlock()

	tm.startThreadLive(th.ID, "", "")
	defer tm.endThreadLive(th.ID)

	if _, err := tm.Steer(context.Background(), th.ID, "steer text"); !errors.Is(err, ErrSteerUnsupported) {
		t.Errorf("err = %v, want ErrSteerUnsupported", err)
	}
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("failed steer remained in transcript: %+v", msgs)
	}
}

func TestThreadManager_Steer_UncertainRemoteDeliveryRetainsMessage(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	tm.SetOneShotSteerRouter(func(context.Context, string, string, string) error {
		return fmt.Errorf("%w: connection reset", ErrSteerDeliveryUncertain)
	})
	tm.startThreadLive(th.ID, "", "")
	defer tm.endThreadLive(th.ID)

	if _, err := tm.Steer(context.Background(), th.ID, "possibly delivered"); !errors.Is(err, ErrSteerDeliveryUncertain) {
		t.Fatalf("err = %v, want ErrSteerDeliveryUncertain", err)
	}
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Content != "possibly delivered" {
		t.Fatalf("uncertain steer message was not retained: %+v", msgs)
	}
}

func TestThreadManager_StopTurn_PreservesPartialOutput(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	tm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		ch := make(chan ChatEvent)
		go func() {
			defer close(ch)
			ch <- ChatEvent{Type: "text", Delta: "partial answer"}
			close(started)
			<-ctx.Done()
		}()
		return ch, nil
	})

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "question", nil); err != nil {
		t.Fatal(err)
	}

	<-started
	stopped := false
	for i := 0; i < 500; i++ {
		if tm.StopTurn(th.ID) {
			stopped = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !stopped {
		t.Fatal("StopTurn never found an in-flight turn")
	}

	reply := waitForThreadMessage(t, tm, th.ID, "partial answer")
	if reply.AgentID != "ag_alice" {
		t.Fatalf("last message sender = %q, want ag_alice", reply.AgentID)
	}
	if !reply.Interrupted {
		t.Error("last message Interrupted = false, want true")
	}
}

func TestThreadManager_StopTurn_Idle(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if tm.StopTurn(th.ID) {
		t.Error("StopTurn on idle thread = true, want false")
	}
}

func TestThreadBusy_LiveOrQueued(t *testing.T) {
	tm := &ThreadManager{threadLive: map[string]*threadLiveState{}}
	if tm.ThreadBusy("th_x") {
		t.Fatal("idle thread reported busy")
	}
	tm.startThreadLive("th_x", "", "")
	if !tm.ThreadBusy("th_x") {
		t.Fatal("running turn not busy")
	}
	tm.registerThreadQueued("th_x", "m2")
	tm.endThreadLive("th_x")
	if !tm.ThreadBusy("th_x") {
		t.Fatal("queued turn between FIFO turns not busy")
	}
	if tm.ThreadBusy("th_y") {
		t.Fatal("unrelated thread reported busy")
	}
	tm.unregisterThreadQueued("th_x", "m2")
	if tm.ThreadBusy("th_x") {
		t.Fatal("thread still busy after queue drained")
	}
}
