package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestThreadSpawnRegistry_RecordsAndDetectsSpawnedSessions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", "")

	if IsSpawnedThreadSession("ag_alice", "") {
		t.Fatal("main conversation reported as spawned")
	}
	if IsSpawnedThreadSession("ag_alice", "thread:x") {
		t.Fatal("unknown session reported as spawned before any record")
	}
	if err := RecordSpawnedThreadSession("ag_alice", "thread:x", ""); err != nil {
		t.Fatal(err)
	}
	if !IsSpawnedThreadSession("ag_alice", "thread:x") {
		t.Fatal("recorded session not detected")
	}
	if IsSpawnedThreadSession("ag_alice", "thread:y") {
		t.Fatal("unrelated session reported as spawned")
	}
	if IsSpawnedThreadSession("ag_bob", "thread:x") {
		t.Fatal("registry leaked across agents")
	}
	if err := RecordSpawnedThreadSession("ag_alice", "", "thread:x"); err == nil {
		t.Fatal("empty session key accepted")
	}
}

func TestThreadSpawnRegistry_UnreadableFailsClosedAndRecordRecovers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", "")

	if err := os.MkdirAll(threadSpawnDir("ag_alice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(threadSpawnRegistryPath("ag_alice"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsSpawnedThreadSession("ag_alice", "thread:any") {
		t.Fatal("unreadable registry must count as spawned")
	}
	if IsSpawnedThreadSession("ag_alice", "") {
		t.Fatal("main conversation must never count as spawned")
	}
	if err := RecordSpawnedThreadSession("ag_alice", "thread:new", ""); err != nil {
		t.Fatal(err)
	}
	if IsSpawnedThreadSession("ag_alice", "thread:any") {
		t.Fatal("registry not rebuilt after a record")
	}
}

func TestThreadSpawnRegistry_Capped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", "")

	for i := 0; i < threadSpawnRegistryLimit+3; i++ {
		if err := RecordSpawnedThreadSession("ag_alice", fmt.Sprintf("k%d", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := loadThreadSpawnRegistry("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Sessions) != threadSpawnRegistryLimit {
		t.Fatalf("registry size = %d, want %d", len(reg.Sessions), threadSpawnRegistryLimit)
	}
	if IsSpawnedThreadSession("ag_alice", "k0") || !IsSpawnedThreadSession("ag_alice", fmt.Sprintf("k%d", threadSpawnRegistryLimit+2)) {
		t.Fatal("registry did not drop the oldest entries")
	}
}

func TestWriteThreadSpawnSourceSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", "")

	var msgs []ThreadSpawnSourceMessage
	for i := 0; i < threadSpawnSnapshotMessages+5; i++ {
		msgs = append(msgs, ThreadSpawnSourceMessage{Speaker: "user", Timestamp: "t", Text: fmt.Sprintf("message-%03d", i)})
	}
	msgs = append(msgs, ThreadSpawnSourceMessage{Speaker: "assistant", Timestamp: "t", Text: strings.Repeat("あ", threadSpawnSnapshotTextLimit+10)})
	msgs = append(msgs, ThreadSpawnSourceMessage{Speaker: "user", Timestamp: "t", Text: "   "})

	path, err := WriteThreadSpawnSourceSnapshot("ag_alice", "th_1", "メインチャット", msgs)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != threadSpawnDir("ag_alice") {
		t.Fatalf("snapshot path %q outside %q", path, threadSpawnDir("ag_alice"))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.HasPrefix(body, "# Source conversation: メインチャット") {
		t.Fatalf("missing heading: %q", body[:80])
	}
	if strings.Contains(body, "message-000") || strings.Contains(body, "message-006") {
		t.Fatal("snapshot kept messages beyond the limit")
	}
	if !strings.Contains(body, "message-007") || !strings.Contains(body, "message-064") {
		t.Fatal("snapshot dropped recent messages")
	}
	if strings.Contains(body, strings.Repeat("あ", threadSpawnSnapshotTextLimit+1)) || !strings.Contains(body, "…(truncated)") {
		t.Fatal("long message not truncated")
	}
}

func TestPruneThreadSpawnSnapshots_KeepsNewest(t *testing.T) {
	dir := t.TempDir()
	base := time.Now().Add(-time.Hour)
	for i := 0; i < threadSpawnSnapshotLimit+2; i++ {
		p := filepath.Join(dir, fmt.Sprintf("s%02d-source.md", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(dir, "spawned.json")
	if err := os.WriteFile(other, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	pruneThreadSpawnSnapshots(dir)
	for _, gone := range []string{"s00-source.md", "s01-source.md"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s not pruned (err=%v)", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "s02-source.md")); err != nil {
		t.Fatalf("newer snapshot pruned: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("non-snapshot file touched: %v", err)
	}
}

func TestBuildThreadSpawnPrompt(t *testing.T) {
	got := BuildThreadSpawnPrompt(ThreadSpawnPrompt{
		SourceLabel: "スレッド「調査」", Title: "PR作成", Brief: "  branch foo を PR にする  ", SourceHistory: "/x/source.md",
	})
	for _, want := range []string{
		"(スレッド「調査」)", "Title: PR作成", "branch foo を PR にする\n", "`/x/source.md`",
		"cannot spawn another thread", "separate worktree",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(BuildThreadSpawnPrompt(ThreadSpawnPrompt{SourceLabel: "x", Title: "t", Brief: "b"}), "recent history is saved") {
		t.Error("history line rendered without a history file")
	}
}

func TestSpawnThread_CreatesNamedThreadWithMarkerAndStartsTurn(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "on it"}
	tm.oneShot = stub.fn

	marker := ThreadSpawnMarker("メインチャット", "do the thing")
	var prepared *Thread
	th, err := tm.SpawnThread(context.Background(), "ag_alice", "Spawned work", marker, func(th *Thread) (string, error) {
		prepared = th
		return "PROMPT BODY", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil || prepared.ID != th.ID {
		t.Fatalf("prepare got %+v, want thread %s", prepared, th.ID)
	}
	if th.Name != "Spawned work" {
		t.Errorf("thread name = %q", th.Name)
	}
	waitForThreadMessage(t, tm, th.ID, "on it")
	msgs, _, _, err := tm.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) < 1 || msgs[0].Content != marker || msgs[0].AgentID != "ag_alice" {
		t.Fatalf("first message = %+v, want agent marker %q", msgs[0], marker)
	}
	if got := stub.lastMessage(); got != "[system message]\nPROMPT BODY" {
		t.Errorf("turn payload = %q", got)
	}
	if got := stub.lastOpts().SessionKey; got != th.SessionKey {
		t.Errorf("SessionKey = %q, want %q", got, th.SessionKey)
	}
}

func TestSpawnThread_PrepareFailureRemovesThread(t *testing.T) {
	tm, _ := setupThreadTest(t)
	stub := &threadStub{reply: "x"}
	tm.oneShot = stub.fn

	var id string
	_, err := tm.SpawnThread(context.Background(), "ag_alice", "Spawned", "marker", func(th *Thread) (string, error) {
		id = th.ID
		return "", errors.New("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want boom", err)
	}
	if _, _, _, err := tm.Messages(id, 10, ""); err == nil {
		t.Fatal("half-made thread was not removed")
	}
	time.Sleep(50 * time.Millisecond)
	if stub.callCount() != 0 {
		t.Fatal("turn started despite prepare failure")
	}
}

func TestThreadSpawnSource_ReturnsNameAndHistoryForOwner(t *testing.T) {
	tm, _ := setupThreadTest(t)
	th, err := tm.Create("ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tm.Rename(context.Background(), th.ID, "調査", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.postThreadReply(th.ID, "ag_alice", "agent said", "", "", nil, "", nil, false); err != nil {
		t.Fatal(err)
	}
	name, msgs, err := tm.ThreadSpawnSource(context.Background(), th.ID, "ag_alice")
	if err != nil {
		t.Fatal(err)
	}
	if name != "調査" {
		t.Errorf("name = %q", name)
	}
	if len(msgs) != 1 || msgs[0].Text != "agent said" || msgs[0].Speaker == "user" {
		t.Errorf("msgs = %+v", msgs)
	}
	if _, _, err := tm.ThreadSpawnSource(context.Background(), th.ID, "ag_bob"); !errors.Is(err, ErrThreadNotFound) {
		t.Errorf("other agent err = %v, want ErrThreadNotFound", err)
	}
}

func TestIsBusyWithUserTurn_OnlyPersonStartedTurns(t *testing.T) {
	m := &Manager{busy: map[string]busyEntry{}}
	if m.IsBusyWithUserTurn("a") {
		t.Fatal("idle agent reported busy")
	}
	for src, want := range map[BusySource]bool{
		BusySourceUser: true, BusySourceBackground: true, BusySourceCron: false, BusySourceNotification: false,
	} {
		m.busy["a"] = busyEntry{source: src}
		if got := m.IsBusyWithUserTurn("a"); got != want {
			t.Errorf("source %v: got %v, want %v", src, got, want)
		}
	}
}
