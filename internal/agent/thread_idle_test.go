package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidThreadIdleAndAgentTimeout(t *testing.T) {
	validCases := []int{-1, 0, 1, 10, 60, maxThreadIdleMinutes}
	for _, m := range validCases {
		if !ValidThreadIdle(m) {
			t.Errorf("ValidThreadIdle(%d) = false, want true", m)
		}
	}
	invalidCases := []int{-2, -100, maxThreadIdleMinutes + 1}
	for _, m := range invalidCases {
		if ValidThreadIdle(m) {
			t.Errorf("ValidThreadIdle(%d) = true, want false", m)
		}
	}

	if got := (&Agent{ThreadIdleMinutes: 0}).ThreadIdleTimeout(); got != defaultThreadIdleTimeout {
		t.Errorf("default timeout = %v, want %v", got, defaultThreadIdleTimeout)
	}
	if got := (&Agent{ThreadIdleMinutes: -1}).ThreadIdleTimeout(); got != 0 {
		t.Errorf("disabled timeout = %v, want 0", got)
	}
	if got := (&Agent{ThreadIdleMinutes: 25}).ThreadIdleTimeout(); got != 25*time.Minute {
		t.Errorf("explicit timeout = %v, want 25m", got)
	}
}

func TestManager_CreateAndUpdateThreadIdleMinutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mgr, err := NewManager(silentLogger())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	initMin := 15
	a, err := mgr.Create(AgentConfig{
		Name:              "thread-idle-agent",
		Tool:              ToolClaude,
		ThreadIdleMinutes: &initMin,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a.ThreadIdleMinutes != 15 {
		t.Fatalf("created ThreadIdleMinutes = %d, want 15", a.ThreadIdleMinutes)
	}

	// Update to disabled (-1)
	off := -1
	updated, err := mgr.Update(a.ID, AgentUpdateConfig{ThreadIdleMinutes: &off})
	if err != nil {
		t.Fatalf("Update(-1): %v", err)
	}
	if updated.ThreadIdleMinutes != -1 {
		t.Fatalf("updated ThreadIdleMinutes = %d, want -1", updated.ThreadIdleMinutes)
	}

	// Reject out-of-range value
	bad := maxThreadIdleMinutes + 1
	if _, err := mgr.Update(a.ID, AgentUpdateConfig{ThreadIdleMinutes: &bad}); err == nil {
		t.Fatal("expected error for out-of-range threadIdleMinutes")
	}
}

func TestClaudeKeyedSession_IdleKeepAliveReuseReapAndDisable(t *testing.T) {
	origIdle := defaultThreadIdleTimeout
	origGrace := keyedLingerGrace
	origClose := keyedCloseGrace
	defaultThreadIdleTimeout = 200 * time.Millisecond
	keyedLingerGrace = 50 * time.Millisecond
	keyedCloseGrace = 20 * time.Millisecond
	t.Cleanup(func() {
		defaultThreadIdleTimeout = origIdle
		keyedLingerGrace = origGrace
		keyedCloseGrace = origClose
	})

	b := newKeyedTestBackend()
	k := newKeyedTestSession(t, b, "thread:th_keepalive")

	// Turn 1 ends with no pending background tasks: process must stay alive.
	sink1, err := k.s.startTurn(context.Background(), &Agent{ID: "test-agent"}, "turn 1", false, false)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(k.pw, `{"type":"assistant","message":{"content":[{"type":"text","text":"r1"}]}}`+"\n")
	io.WriteString(k.pw, `{"type":"result","subtype":"success","result":"r1"}`+"\n")
	_ = doneOf(t, collect(t, sink1, 3*time.Second))

	select {
	case <-k.killed:
		t.Fatal("keyed session closed immediately instead of staying warm")
	case <-time.After(60 * time.Millisecond):
	}

	// Turn 2 reuses the exact same live process before timeout.
	sink2, err := k.s.startTurn(context.Background(), &Agent{ID: "test-agent"}, "turn 2", false, false)
	if err != nil {
		t.Fatalf("second turn on warm keyed session failed: %v", err)
	}
	io.WriteString(k.pw, `{"type":"assistant","message":{"content":[{"type":"text","text":"r2"}]}}`+"\n")
	io.WriteString(k.pw, `{"type":"result","subtype":"success","result":"r2"}`+"\n")
	_ = doneOf(t, collect(t, sink2, 3*time.Second))

	// Idle timeout eventually reaps the session.
	waitKilled(t, k, 2*time.Second)

	// Disabling via setKeyedIdleTimeout(-1) closes an idle warm session right away.
	defaultThreadIdleTimeout = time.Hour
	k2 := newKeyedTestSession(t, b, "thread:th_disable")
	sink3, err := k2.s.startTurn(context.Background(), &Agent{ID: "test-agent"}, "hi", false, false)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(k2.pw, `{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}`+"\n")
	io.WriteString(k2.pw, `{"type":"result","subtype":"success","result":"ok"}`+"\n")
	_ = doneOf(t, collect(t, sink3, 3*time.Second))

	b.setKeyedIdleTimeout(&Agent{
		ID:                "test-agent",
		ThreadIdleMinutes: -1,
		UpdatedAt:         "2027-01-01T03:50:00Z",
	})
	waitKilled(t, k2, 2*time.Second)
}

func TestClaudeKeyedSession_LRUEvictsOldestIdle(t *testing.T) {
	origIdle := defaultThreadIdleTimeout
	origCap := maxIdleKeyedSessionsPerAgent
	origClose := keyedCloseGrace
	defaultThreadIdleTimeout = time.Hour
	maxIdleKeyedSessionsPerAgent = 2
	keyedCloseGrace = 20 * time.Millisecond
	t.Cleanup(func() {
		defaultThreadIdleTimeout = origIdle
		maxIdleKeyedSessionsPerAgent = origCap
		keyedCloseGrace = origClose
	})

	b := newKeyedTestBackend()
	k1 := newKeyedTestSession(t, b, "thread:t1")
	k1.s.mu.Lock()
	k1.s.lastActivity = time.Now().Add(-10 * time.Minute)
	k1.s.mu.Unlock()

	k2 := newKeyedTestSession(t, b, "thread:t2")
	k2.s.mu.Lock()
	k2.s.lastActivity = time.Now().Add(-5 * time.Minute)
	k2.s.mu.Unlock()

	// Spawning a 3rd keyed session (keepPoolKey = t3) with cap=2 leaves room for
	// 1 other idle session -> oldest (t1) must be evicted while t2 stays warm.
	b.evictExcessIdleKeyed("test-agent", keyedPoolKey("test-agent", "thread:t3"))
	waitKilled(t, k1, 2*time.Second)
	select {
	case <-k2.killed:
		t.Fatal("newer idle session t2 should not have been evicted")
	case <-time.After(60 * time.Millisecond):
	}
}

func TestAgyPersistent_KeyedSessionReuseAndIdleReap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	origIdle := defaultThreadIdleTimeout
	defaultThreadIdleTimeout = 250 * time.Millisecond
	t.Cleanup(func() { defaultThreadIdleTimeout = origIdle })

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)

	a := &Agent{ID: "ag_agykeyed"}
	key := "thread:th_agy_1"

	// Turn 1 on keyed thread spawns persistent process.
	ch1, err := b.Chat(context.Background(), a, "hello 1", "SYS", ChatOptions{SessionKey: key})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if d := collectAgyTurn(t, ch1); d.Type != "done" {
		t.Fatalf("turn 1 event = %+v", d)
	}
	if !b.HasKeyedSession(a.ID, key) {
		t.Fatal("expected live keyed agy session after turn 1")
	}

	// Turn 2 on same thread reuses the same live PID.
	ch2, err := b.Chat(context.Background(), a, "hello 2", "SYS", ChatOptions{SessionKey: key})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if d := collectAgyTurn(t, ch2); d.Type != "done" {
		t.Fatalf("turn 2 event = %+v", d)
	}
	rawPids, err := os.ReadFile(pidLog)
	if err != nil {
		t.Fatal(err)
	}
	pids := strings.Fields(string(rawPids))
	if len(pids) != 1 {
		t.Fatalf("expected 1 spawned agy process reused across 2 turns, got pids=%v", pids)
	}

	// Main chat runs concurrently on its own persistent session without evicting the keyed one.
	chMain, err := b.Chat(context.Background(), a, "main hi", "SYS", ChatOptions{})
	if err != nil {
		t.Fatalf("main turn: %v", err)
	}
	if d := collectAgyTurn(t, chMain); d.Type != "done" {
		t.Fatalf("main event = %+v", d)
	}
	if !b.HasLiveSession(a.ID) || !b.HasKeyedSession(a.ID, key) {
		t.Fatalf("expected both main (%v) and keyed (%v) sessions live",
			b.HasLiveSession(a.ID), b.HasKeyedSession(a.ID, key))
	}

	// Wait for keyed idle timeout to reap only the keyed session (main stays live).
	deadline := time.Now().Add(3 * time.Second)
	for b.HasKeyedSession(a.ID, key) && time.Now().Before(deadline) {
		time.Sleep(30 * time.Millisecond)
	}
	if b.HasKeyedSession(a.ID, key) {
		t.Fatal("keyed agy session was not reaped after idle timeout")
	}
	if !b.HasLiveSession(a.ID) {
		t.Fatal("main agy session should still be live after keyed reap")
	}

	// ThreadIdleMinutes == -1 uses per-turn path and does not pool a keyed session.
	aOff := &Agent{ID: a.ID, ThreadIdleMinutes: -1}
	chOff, err := b.Chat(context.Background(), aOff, "off", "SYS", ChatOptions{SessionKey: "thread:th_off"})
	if err != nil {
		t.Fatalf("disabled idle turn: %v", err)
	}
	if d := collectAgyTurn(t, chOff); d.Type != "done" {
		t.Fatalf("off event = %+v", d)
	}
	if b.HasKeyedSession(a.ID, "thread:th_off") {
		t.Fatal("expected no pooled keyed session when ThreadIdleMinutes == -1")
	}
}

func TestPiPersistent_KeyedSessionIdleReapAndDisableAndLRU(t *testing.T) {
	origIdle := defaultThreadIdleTimeout
	origCap := maxIdleKeyedSessionsPerAgent
	defaultThreadIdleTimeout = 150 * time.Millisecond
	maxIdleKeyedSessionsPerAgent = 2
	t.Cleanup(func() {
		defaultThreadIdleTimeout = origIdle
		maxIdleKeyedSessionsPerAgent = origCap
	})

	b := NewPiBackend(silentLogger(), nil)
	makeStub := func(key string, last time.Time) *piPersistentSession {
		cfgDir := t.TempDir()
		pk := keyedPoolKey("ag_pi", key)
		s := &piPersistentSession{
			b:            b,
			agentID:      "ag_pi",
			poolKey:      pk,
			sessionKey:   key,
			keyed:        true,
			cfgDir:       cfgDir,
			logger:       silentLogger(),
			stdinW:       &piStdinWriter{w: nopWriteCloser{io.Discard}},
			killed:       make(chan struct{}),
			identReady:   make(chan struct{}),
			state:        sessIdle,
			lastActivity: last,
		}
		close(s.identReady)
		close(s.killed)
		b.sessMu.Lock()
		b.sessions[pk] = s
		b.sessMu.Unlock()
		return s
	}

	// Idle reap fires after defaultThreadIdleTimeout.
	s1 := makeStub("thread:pi_1", time.Now())
	s1.mu.Lock()
	if !s1.resetReapTimerLocked() {
		t.Fatal("expected reap timer armed")
	}
	s1.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for b.HasKeyedSession("ag_pi", "thread:pi_1") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if b.HasKeyedSession("ag_pi", "thread:pi_1") {
		t.Fatal("expected pi keyed session to be reaped after timeout")
	}

	// LRU eviction drops oldest idle keyed session when cap is exceeded.
	defaultThreadIdleTimeout = time.Hour
	_ = makeStub("thread:pi_old", time.Now().Add(-10*time.Minute))
	_ = makeStub("thread:pi_new", time.Now().Add(-2*time.Minute))
	b.evictExcessIdleKeyed("ag_pi", keyedPoolKey("ag_pi", "thread:pi_newest"))
	if b.HasKeyedSession("ag_pi", "thread:pi_old") {
		t.Fatal("expected oldest idle pi keyed session to be evicted")
	}
	if !b.HasKeyedSession("ag_pi", "thread:pi_new") {
		t.Fatal("expected newer idle pi keyed session to remain")
	}

	// Disabling via setKeyedIdleTimeout(-1) closes remaining idle keyed session immediately.
	b.setKeyedIdleTimeout(&Agent{
		ID:                "ag_pi",
		ThreadIdleMinutes: -1,
		UpdatedAt:         "2027-01-01T03:55:00Z",
	})
	if b.HasKeyedSession("ag_pi", "thread:pi_new") {
		t.Fatal("expected pi keyed session to be evicted when ThreadIdleMinutes set to -1")
	}
}
