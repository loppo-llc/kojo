package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func waitThreadIdle(t *testing.T, tm *ThreadManager, threadID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := tm.threadTurns.TryReserve(threadID); ok {
			r.Release()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("thread %s never went idle", threadID)
}

func threadContents(t *testing.T, tm *ThreadManager, threadID string) []string {
	t.Helper()
	msgs, _, _, err := tm.Messages(threadID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Content
	}
	return out
}

func TestRewindThread_TruncatesAndFreshensNextTurnOnly(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "pong"}
	tm.oneShot = stub.fn
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := tm.PostUserMessage(ctx, th.ID, "one", nil); err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	second, err := tm.PostUserMessage(ctx, th.ID, "two", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	if got := threadContents(t, tm, th.ID); len(got) != 4 {
		t.Fatalf("before rewind = %q, want 4 messages", got)
	}
	if stub.lastOpts().ForceFreshSession {
		t.Fatal("ordinary turn ran with ForceFreshSession")
	}

	res, err := tm.Rewind(th.ID, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.MessagesRemoved != 2 {
		t.Errorf("MessagesRemoved = %d, want 2", res.MessagesRemoved)
	}
	if got := threadContents(t, tm, th.ID); len(got) != 2 || got[0] != "one" || got[1] != "pong" {
		t.Fatalf("after rewind = %q, want [one pong]", got)
	}
	if head := tm.LatestMessageID(th.ID); head == "" || head == second.ID {
		t.Errorf("latestMsgID cache = %q, want the surviving head", head)
	}

	tm.threadFresh.mu.Lock()
	tm.threadFresh.pending = nil
	tm.threadFresh.mu.Unlock()

	if _, err := tm.PostUserMessage(ctx, th.ID, "three", nil); err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	opts := stub.lastOpts()
	if !opts.ForceFreshSession {
		t.Fatal("first turn after rewind did not force a fresh native session")
	}
	for _, h := range opts.History {
		if h.Text == "two" {
			t.Fatalf("rewound message leaked into history: %+v", opts.History)
		}
	}
	if len(opts.History) != 2 {
		t.Errorf("history len = %d, want 2 (one, pong)", len(opts.History))
	}

	if _, err := tm.PostUserMessage(ctx, th.ID, "four", nil); err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	if stub.lastOpts().ForceFreshSession {
		t.Fatal("marker not consumed: second turn after rewind still forced fresh")
	}
}

func TestRewindThread_KeepsMarkerWhenTurnFailsToStart(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "pong"}
	tm.oneShot = stub.fn
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := tm.PostUserMessage(ctx, th.ID, "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	if _, err := tm.Rewind(th.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if got := threadContents(t, tm, th.ID); len(got) != 0 {
		t.Fatalf("after rewind = %q, want empty", got)
	}

	var calls []bool
	tm.oneShot = func(ctx context.Context, agentID, msg string, opts OneShotOpts) (<-chan ChatEvent, error) {
		calls = append(calls, opts.ForceFreshSession)
		if len(calls) == 1 {
			return nil, errors.New("holder unreachable")
		}
		return stub.fn(ctx, agentID, msg, opts)
	}
	for _, text := range []string{"retry1", "retry2", "retry3"} {
		if _, err := tm.PostUserMessage(ctx, th.ID, text, nil); err != nil {
			t.Fatal(err)
		}
		waitThreadIdle(t, tm, th.ID)
	}
	if len(calls) != 3 || !calls[0] || !calls[1] || calls[2] {
		t.Fatalf("ForceFreshSession per turn = %v, want [true true false]", calls)
	}
}

func TestRewindThread_RejectsBusyAndMissing(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{blockUntilCtx: true}
	tm.oneShot = stub.fn
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.Rewind(th.ID, msg.ID); !errors.Is(err, ErrAgentBusy) {
		t.Fatalf("rewind during a turn: err = %v, want ErrAgentBusy", err)
	}
	for deadline := time.Now().Add(3 * time.Second); stub.callCount() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := tm.Rewind(th.ID, msg.ID); !errors.Is(err, ErrAgentBusy) {
		t.Fatalf("rewind while the backend runs: err = %v, want ErrAgentBusy", err)
	}
	for deadline := time.Now().Add(3 * time.Second); !tm.StopTurn(th.ID) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	waitThreadIdle(t, tm, th.ID)
	if got := threadContents(t, tm, th.ID); len(got) == 0 || got[0] != "ping" {
		t.Fatalf("busy rejection touched the transcript: %q", got)
	}

	if _, err := tm.Rewind(th.ID, "tm_missing"); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("unknown message: err = %v, want ErrMessageNotFound", err)
	}
	if _, err := tm.Rewind("th_missing", msg.ID); !errors.Is(err, ErrThreadNotFound) {
		t.Fatalf("unknown thread: err = %v, want ErrThreadNotFound", err)
	}
}

func TestRewindThread_RefusesWhileCodexGoalBound(t *testing.T) {
	tm, _ := setupThreadTest(t)
	tm.oneShot = (&threadStub{reply: "pong"}).fn
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := tm.PostUserMessage(context.Background(), th.ID, "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	writeCodexThreadRef("ag_alice", th.SessionKey, codexThreadRef{
		ThreadID: "019e7cc9-dd5e-7971-b654-7840c683879e",
		Goal:     &GoalBinding{State: &CodexGoal{Status: "active"}},
	}, tm.logger)
	if _, err := tm.Rewind(th.ID, msg.ID); !errors.Is(err, ErrThreadGoalBound) {
		t.Fatalf("err = %v, want ErrThreadGoalBound", err)
	}
	if got := threadContents(t, tm, th.ID); len(got) != 2 {
		t.Fatalf("refused rewind touched the transcript: %q", got)
	}
	if tm.threadFreshSessionPending(th.ID) {
		t.Fatal("refused rewind left a fresh-session marker")
	}
}

func TestRewindThread_ResetsAutoTitleOnlyWhenTranscriptEmptied(t *testing.T) {
	tm, _ := setupThreadTest(t)
	tm.oneShot = (&threadStub{reply: "pong"}).fn
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := tm.PostUserMessage(ctx, th.ID, "plan the trip", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	second, err := tm.PostUserMessage(ctx, th.ID, "more", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	name := func() string {
		got, ok := tm.Get(th.ID)
		if !ok {
			t.Fatal("thread vanished")
		}
		return got.Name
	}
	if name() != "plan the trip" {
		t.Fatalf("auto-title = %q", name())
	}
	if _, err := tm.Rewind(th.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if name() != "plan the trip" {
		t.Fatalf("partial rewind changed the title to %q", name())
	}
	if _, err := tm.Rewind(th.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if name() != DefaultThreadName {
		t.Fatalf("emptying rewind kept title %q, want default", name())
	}
	if _, err := tm.PostUserMessage(ctx, th.ID, "new topic", nil); err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	if name() != "new topic" {
		t.Fatalf("re-title = %q, want %q", name(), "new topic")
	}
}

func TestRewindThread_DropsStaleBackgroundTurnUntilFreshTurn(t *testing.T) {
	tm, _ := setupThreadTest(t)
	tm.oneShot = (&threadStub{reply: "pong"}).fn
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	msg, err := tm.PostUserMessage(ctx, th.ID, "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	if _, err := tm.Rewind(th.ID, msg.ID); err != nil {
		t.Fatal(err)
	}

	background := func(text string) (aborted bool) {
		events := make(chan ChatEvent, 1)
		events <- ChatEvent{Type: "done", Message: &Message{Content: text}}
		close(events)
		tm.runKeyedBackgroundTurn(context.Background(), "ag_alice", th.ID, th.SessionKey, events, func(error) { aborted = true }, generateThreadMessageID(), false)
		return aborted
	}
	if !background("stale result") {
		t.Fatal("pre-fresh background turn was not aborted")
	}
	if got := threadContents(t, tm, th.ID); len(got) != 0 {
		t.Fatalf("stale background result posted: %q", got)
	}

	if _, err := tm.PostUserMessage(ctx, th.ID, "two", nil); err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, tm, th.ID)
	background("fresh result")
	got := threadContents(t, tm, th.ID)
	if len(got) != 3 || got[2] != "fresh result" {
		t.Fatalf("post-fresh background result = %q, want it posted", got)
	}
}
