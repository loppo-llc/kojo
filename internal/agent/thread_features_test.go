package agent

import (
	"context"
	"testing"
	"time"
)

func TestCreateThread_AlwaysNewThread(t *testing.T) {
	tm, _ := setupThreadTest(t)

	a, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	b, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID {
		t.Fatalf("Create deduped: both threads have id %s", a.ID)
	}
	for _, th := range []*Thread{a, b} {
		if th.AgentID != "ag_alice" {
			t.Errorf("agentId = %q, want ag_alice", th.AgentID)
		}
		if th.Name != DefaultThreadName {
			t.Errorf("default name = %q, want %q", th.Name, DefaultThreadName)
		}
		if th.SessionKey != ThreadSessionKeyPrefix+th.ID {
			t.Errorf("sessionKey = %q, want %q", th.SessionKey, ThreadSessionKeyPrefix+th.ID)
		}
	}
}

type usageThreadStub struct {
	reply string
	usage *Usage
}

func (s *usageThreadStub) fn(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
	ch := make(chan ChatEvent, 3)
	if s.reply != "" {
		ch <- ChatEvent{Type: "text", Delta: s.reply}
	}
	ch <- ChatEvent{Type: "done", Usage: s.usage}
	close(ch)
	return ch, nil
}

func TestThreadTurn_PersistsUsage(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &usageThreadStub{
		reply: "answer",
		usage: &Usage{InputTokens: 120, OutputTokens: 45, CacheReadInputTokens: 30, CacheCreationInputTokens: 10},
	}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "question", nil); err != nil {
		t.Fatal(err)
	}
	reply := waitForThreadMessage(t, tm, th.ID, "answer")
	if reply.Usage == nil {
		t.Fatalf("reply usage not persisted")
	}
	if reply.Usage.InputTokens != 120 || reply.Usage.OutputTokens != 45 ||
		reply.Usage.CacheReadInputTokens != 30 || reply.Usage.CacheCreationInputTokens != 10 {
		t.Errorf("usage = %+v, want {120 45 30 10}", *reply.Usage)
	}
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.AgentID == UserSenderID && m.Usage != nil {
			t.Errorf("user message unexpectedly has usage")
		}
	}
}

type thinkingToolUsesThreadStub struct {
	reply    string
	thinking string
	toolUses []ToolUse
}

func (s *thinkingToolUsesThreadStub) fn(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
	ch := make(chan ChatEvent, 3)
	if s.reply != "" {
		ch <- ChatEvent{Type: "text", Delta: s.reply}
	}
	ch <- ChatEvent{Type: "done", Message: &Message{
		Content:  s.reply,
		Thinking: s.thinking,
		ToolUses: s.toolUses,
	}}
	close(ch)
	return ch, nil
}

func TestThreadTurn_PersistsThinkingAndToolUses(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	mgr.mu.Lock()
	mgr.agents["ag_alice"].Model = "opus"
	mgr.agents["ag_alice"].Effort = "high"
	mgr.mu.Unlock()
	stub := &thinkingToolUsesThreadStub{
		reply:    "answer",
		thinking: "let me consider this carefully",
		toolUses: []ToolUse{{ID: "tu_1", Name: "shell", Input: "ls -la"}},
	}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "question", nil); err != nil {
		t.Fatal(err)
	}
	reply := waitForThreadMessage(t, tm, th.ID, "answer")
	if reply.Thinking != "let me consider this carefully" {
		t.Errorf("thinking = %q, want %q", reply.Thinking, "let me consider this carefully")
	}
	if len(reply.ToolUses) != 1 || reply.ToolUses[0].Name != "shell" || reply.ToolUses[0].Input != "ls -la" {
		t.Errorf("toolUses = %+v, want [{shell ls -la}]", reply.ToolUses)
	}

	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	var reloaded *ThreadMessage
	for _, m := range msgs {
		if m.ID == reply.ID {
			reloaded = m
		}
	}
	if reloaded == nil {
		t.Fatalf("reply %s not found on reload", reply.ID)
	}
	if reloaded.Thinking != "let me consider this carefully" {
		t.Errorf("reloaded thinking = %q", reloaded.Thinking)
	}
	if len(reloaded.ToolUses) != 1 || reloaded.ToolUses[0].Name != "shell" {
		t.Errorf("reloaded toolUses = %+v", reloaded.ToolUses)
	}
	if reloaded.Model != "opus" || reloaded.Effort != "high" {
		t.Errorf("reloaded (model, effort) = (%q, %q), want (opus, high)", reloaded.Model, reloaded.Effort)
	}
	if reloaded.Interrupted {
		t.Errorf("reloaded interrupted = true, want false")
	}
}

func TestThreadAutoTitle_SetOnceNotOverwritten(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "ok"}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if th.Name != DefaultThreadName {
		t.Fatalf("initial name = %q, want default %q", th.Name, DefaultThreadName)
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "Fix the flaky build please", nil); err != nil {
		t.Fatal(err)
	}
	waitForThreadMessage(t, tm, th.ID, "ok")

	var titled string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cur, ok := tm.Get(th.ID); ok && cur.Name != DefaultThreadName {
			titled = cur.Name
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if titled != "Fix the flaky build please" {
		t.Fatalf("auto-title = %q, want first user message", titled)
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "Now add a test", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	cur, _ := tm.Get(th.ID)
	if cur.Name != titled {
		t.Errorf("title overwritten on later turn: %q, want %q", cur.Name, titled)
	}
}

type liveThreadStub struct {
	release chan struct{}
}

func (s *liveThreadStub) fn(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
	ch := make(chan ChatEvent)
	go func() {
		defer close(ch)
		ch <- ChatEvent{Type: "status", Status: "thinking"}
		ch <- ChatEvent{Type: "thinking", Delta: "pondering "}
		ch <- ChatEvent{Type: "thinking", Delta: "deeply"}
		ch <- ChatEvent{Type: "tool_use", ToolUseID: "tu_1", ToolName: "shell", ToolInput: `{"cmd":"ls"}`}
		ch <- ChatEvent{Type: "tool_result", ToolUseID: "tu_1", ToolName: "shell", ToolOutput: "file1\nfile2"}
		ch <- ChatEvent{Type: "text", Delta: "here "}
		ch <- ChatEvent{Type: "text", Delta: "is the answer"}
		<-s.release
		ch <- ChatEvent{Type: "done", Message: &Message{Content: "here is the answer"}}
	}()
	return ch, nil
}

func TestThreadLive_ShowsAccumulatedSnapshotMidTurnThenClears(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &liveThreadStub{release: make(chan struct{})}
	tm.oneShot = stub.fn

	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}

	var active bool
	var snap ThreadLiveSnapshot
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		active, snap = tm.ThreadLive(th.ID)
		if active && snap.Text == "here is the answer" &&
			len(snap.ToolUses) == 1 && snap.ToolUses[0].Output != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !active {
		t.Fatalf("ThreadLive not active mid-turn")
	}
	if snap.Status != "thinking" || snap.Thinking != "pondering deeply" || snap.Text != "here is the answer" {
		t.Errorf("unexpected snapshot: %+v", snap)
	}
	if len(snap.ToolUses) != 1 || snap.ToolUses[0].Output != "file1\nfile2" {
		t.Errorf("toolUses = %+v", snap.ToolUses)
	}

	close(stub.release)
	waitForThreadMessage(t, tm, th.ID, "here is the answer")

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a, _ := tm.ThreadLive(th.ID); !a {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ThreadLive entry still active after turn completed")
}

func TestDeriveThreadTitle(t *testing.T) {
	cases := map[string]string{
		"":                    "",
		"   ":                 "",
		"\n\n  hi there ":     "hi there",
		"first line\nsecond":  "first line",
		"  spaced   out  now": "spaced out now",
	}
	for in, want := range cases {
		if got := deriveThreadTitle(in); got != want {
			t.Errorf("deriveThreadTitle(%q) = %q, want %q", in, got, want)
		}
	}
	long := "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz"
	got := deriveThreadTitle(long)
	if []rune(got)[len([]rune(got))-1] != '…' {
		t.Errorf("expected ellipsis on truncated title, got %q", got)
	}
	if len([]rune(got)) != threadTitleMaxLen+1 {
		t.Errorf("len(runes) = %d, want %d", len([]rune(got)), threadTitleMaxLen+1)
	}
}
