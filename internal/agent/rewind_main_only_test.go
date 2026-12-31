package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// isolateTestHome points both HOME (POSIX) and USERPROFILE (Windows) at a
// fresh temp directory so os.UserHomeDir() never touches the host profile.
func isolateTestHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// mustSymlink creates a symlink, skipping the test on Windows when the host
// lacks symlink creation privilege.
func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on this Windows host: %v", err)
		}
		t.Fatal(err)
	}
}

// A main-chat rewind must not reach thread / external turns: they keep
// running and their keyed native sessions stay resumable for every backend.
func TestRewindToMessage_LeavesOneShotsAndKeyedSessions(t *testing.T) {
	mgr := newSealTestManager(t)
	isolateTestHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("GROK_HOME", t.TempDir())
	a, err := mgr.Create(AgentConfig{Name: "rewindmain"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)
	const key = "groupdm:gd_thread"
	log := silentLogger()

	// A running thread turn.
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	osID := mgr.trackOneShotCause(a.ID, cancel, key, "", "")
	defer mgr.untrackOneShot(a.ID, osID)

	// codex
	const codexMain, codexKeyed = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	writeCodexThreadRef(a.ID, "", codexThreadRef{ThreadID: codexMain}, log)
	writeCodexThreadRef(a.ID, key, codexThreadRef{ThreadID: codexKeyed}, log)
	// pi
	if err := ensurePiHome(piHome(dir)); err != nil {
		t.Fatal(err)
	}
	const piMain, piKeyed = "2026-12-31T00-00-00-000Z_main.jsonl", "2026-12-31T00-00-01-000Z_keyed.jsonl"
	for _, fn := range []string{piMain, piKeyed} {
		if err := os.WriteFile(filepath.Join(piSessionsDir(piHome(dir)), fn), []byte(`{"type":"session","version":3,"id":"x","cwd":"`+dir+`"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writePiSessionFileFor(dir, "", piMain); err != nil {
		t.Fatal(err)
	}
	if err := writePiSessionFileFor(dir, key, piKeyed); err != nil {
		t.Fatal(err)
	}
	// agy: the main conversation cannot be trimmed (no native db), so it
	// is dropped; the keyed one stays.
	writeAgyConversationID(dir, "", agyIDA, log)
	writeAgyConversationID(dir, key, agyIDB, log)
	seedAgyConversation(t, agyIDB)
	// claude: one main and one keyed JSONL, both with a turn after the
	// rewind point.
	absDir, _ := filepath.Abs(dir)
	proj := claudeProjectDir(absDir)
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	line := `{"type":"user","timestamp":"` + later + `","message":{"role":"user","content":"after"}}` + "\n"
	claudeMain := filepath.Join(proj, expectedClaudeSessionID(a.ID, "", false)+".jsonl")
	claudeKeyed := filepath.Join(proj, expectedClaudeSessionID(a.ID, key, false)+".jsonl")
	for _, p := range []string{claudeMain, claudeKeyed} {
		if err := os.WriteFile(p, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	msg := &Message{ID: "msg_rewind_main", Role: "user", Content: "rewind me", Timestamp: time.Now().Format(time.RFC3339)}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := mgr.RewindToMessage(a.ID, msg.ID); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("rewind waited for the running thread turn")
	}

	if ctx.Err() != nil {
		t.Fatalf("rewind cancelled the thread turn: %v", context.Cause(ctx))
	}
	if ref, _ := readCodexThreadRef(a.ID, ""); ref != nil {
		t.Error("codex main ref survived")
	}
	if ref, _ := readCodexThreadRef(a.ID, key); ref == nil || ref.ThreadID != codexKeyed {
		t.Errorf("codex keyed ref = %+v", ref)
	}
	if got := readPiSessionFileFor(dir, ""); got != "" {
		t.Errorf("pi main ref survived: %s", got)
	}
	if got := filepath.Base(readPiSessionFileFor(dir, key)); got != piKeyed {
		t.Errorf("pi keyed ref = %q, want %q", got, piKeyed)
	}
	if got := readAgyConversationID(dir, ""); got != "" {
		t.Errorf("agy main ref survived: %s", got)
	}
	if !agyCanResumeSession(a.ID, key) {
		t.Error("agy thread cannot resume after rewind")
	}
	if _, err := os.Stat(claudeMain); !os.IsNotExist(err) {
		t.Errorf("claude main JSONL not trimmed: %v", err)
	}
	if b, err := os.ReadFile(claudeKeyed); err != nil || string(b) != line {
		t.Errorf("claude keyed JSONL changed: %q %v", b, err)
	}
}

// A memory truncate still stops external turns: it rewrites memory they may
// be writing.
func TestTruncateMemoryAt_StillCancelsOneShots(t *testing.T) {
	mgr := newSealTestManager(t)
	a, err := mgr.Create(AgentConfig{Name: "truncatemain"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var osID int64
	osID = mgr.trackOneShotCause(a.ID, func(c error) {
		cancel(c)
		go mgr.untrackOneShot(a.ID, osID)
	}, "groupdm:gd_thread", "", "")
	if _, err := mgr.TruncateMemoryAt(a.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	var sc *StopCause
	if ctx.Err() == nil || !errors.As(context.Cause(ctx), &sc) {
		t.Fatalf("truncate did not stop the thread turn: %v", context.Cause(ctx))
	}
}

// If main and a keyed (thread) ref share the same agy conversation, a rewind
// must not trim or delete the shared DB: it drops only the main ref.
func TestRewindToMessage_SharedAgyConversationPreserved(t *testing.T) {
	isolateTestHome(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	mgr, err := NewManager(silentLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	a, err := mgr.Create(AgentConfig{Name: "agyshared", Tool: ToolGeminiAgy})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)
	const key = "groupdm:gd_shared"
	writeAgyConversationID(dir, "", agyIDA, silentLogger())
	writeAgyConversationID(dir, key, agyIDA, silentLogger())

	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	ends := writeAgyFixture(t, agyIDA, base)
	beforeSteps, _, _ := agyFixtureCounts(t, agyIDA)
	var ids []string
	for turn := 0; turn < 3; turn++ {
		start := base.Add(time.Duration(turn) * time.Minute)
		u := newUserMessage(fmt.Sprintf("u%d", turn), nil)
		u.Timestamp = start.Add(-time.Second).Format(time.RFC3339)
		r := newAssistantMessage()
		r.Content = fmt.Sprintf("a%d", turn)
		r.Timestamp = ends[turn].Add(time.Second).Format(time.RFC3339)
		for _, msg := range []*Message{u, r} {
			if err := appendMessage(a.ID, msg); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, msg.ID)
		}
	}

	// Rewind to turn 2 (normally trims the agy DB in place).
	res, err := mgr.RewindToMessage(a.ID, ids[4])
	if err != nil {
		t.Fatal(err)
	}
	if !res.AgyConversationCleared {
		t.Errorf("AgyConversationCleared = false, want true")
	}
	if got := readAgyConversationID(dir, ""); got != "" {
		t.Errorf("main ref survived: %s", got)
	}
	if !agyCanResumeSession(a.ID, key) {
		t.Errorf("shared keyed agy session cannot resume after rewind")
	}
	if gotSteps, _, _ := agyFixtureCounts(t, agyIDA); gotSteps != beforeSteps {
		t.Errorf("shared agy DB was trimmed: steps = %d, want %d", gotSteps, beforeSteps)
	}
}

// If main and a keyed (thread) ref share the same grok session, a rewind must
// leave the shared session directory and keyed ref intact and drop only the
// main ref.
func TestRewindToMessage_SharedGrokSessionPreserved(t *testing.T) {
	mgr := newSealTestManager(t)
	t.Setenv("GROK_HOME", t.TempDir())
	a, err := mgr.Create(AgentConfig{Name: "grokshared"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)
	const (
		key      = "groupdm:gd_grok_shared"
		sharedID = "019e58b1-4444-7202-9cff-1647e57116d5"
	)
	turn0 := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	turn1 := turn0.Add(5 * time.Minute)
	sessPath := filepath.Join(grokSessionDir(dir), sharedID)
	grokSessionFixture(t, sessPath, turn0, turn1)
	writeGrokSessionIDFor(dir, "", sharedID, silentLogger())
	writeGrokSessionIDFor(dir, key, sharedID, silentLogger())

	// Cut before turn0 (would delete the whole session dir if not shared).
	msg := &Message{
		ID:        "msg_grok_shared",
		Role:      "user",
		Content:   "rewind before turn0",
		Timestamp: turn0.Add(-time.Minute).Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); err != nil {
		t.Fatal(err)
	}
	if got := readGrokSessionID(dir); got != "" {
		t.Errorf("grok main ref survived: %s", got)
	}
	if got := readGrokSessionIDFor(dir, key); got != sharedID {
		t.Errorf("grok keyed ref = %q, want %q", got, sharedID)
	}
	if got := countLines(t, filepath.Join(sessPath, "chat_history.jsonl")); got != 34 {
		t.Errorf("shared grok session modified: lines = %d, want 34", got)
	}
}

// If a keyed Codex ref cannot be read during a rewind, kojo cannot verify
// that the main thread isn't shared with it, so native rollout data must stay
// while the main ref is still dropped.
func TestRewindToMessage_CodexUnreadableKeyedRefKeepsNativeData(t *testing.T) {
	mgr := newSealTestManager(t)
	codexRoot := t.TempDir()
	t.Setenv("CODEX_HOME", codexRoot)
	a, err := mgr.Create(AgentConfig{Name: "codexunreadable"})
	if err != nil {
		t.Fatal(err)
	}
	const mainTID = "33333333-3333-4333-8333-333333333333"
	rolloutRel := filepath.Join("sessions", "2026", "12", "04", "rollout-"+mainTID+".jsonl")
	rolloutPath := filepath.Join(codexRoot, rolloutRel)
	if err := os.MkdirAll(filepath.Dir(rolloutPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rolloutPath, []byte(`{"type":"session"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCodexThreadRef(a.ID, "", codexThreadRef{ThreadID: mainTID, RolloutPath: rolloutPath}, silentLogger())

	// Write a corrupt keyed ref so readCodexThreadRefFile fails.
	badKeyedPath := filepath.Join(codexThreadRefDir(a.ID), codexThreadRefName("groupdm:gd_corrupt"))
	if err := os.WriteFile(badKeyedPath, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}

	msg := &Message{
		ID:        "msg_codex_unreadable",
		Role:      "user",
		Content:   "rewind",
		Timestamp: time.Now().Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); err != nil {
		t.Fatal(err)
	}
	if ref, _ := readCodexThreadRef(a.ID, ""); ref != nil {
		t.Errorf("codex main ref survived: %+v", ref)
	}
	if _, err := os.Stat(rolloutPath); err != nil {
		t.Errorf("codex rollout removed despite unreadable keyed ref: %v", err)
	}
}

// Rewind must refuse to traverse symlinked OpenCode, Codex, or Grok state
// directories and leave files outside the agent dir untouched.
func TestRewindToMessage_RefusesStateSymlinks(t *testing.T) {
	mgr := newSealTestManager(t)
	a, err := mgr.Create(AgentConfig{Name: "rewindsymlink"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)

	// Pi: .pi-home -> external dir with real kojo/session_id.
	extPi := t.TempDir()
	extPiSession := filepath.Join(extPi, "kojo", "session_id")
	if err := os.MkdirAll(filepath.Dir(extPiSession), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extPiSession, []byte("2026-12-31T00-00-00-000Z_ext.jsonl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, extPi, piHome(dir))

	// Codex: .codex/threads -> external dir with main.json.
	extCodex := t.TempDir()
	extCodexMain := filepath.Join(extCodex, "main.json")
	if err := os.WriteFile(extCodexMain, []byte(`{"thread_id":"44444444-4444-4444-8444-444444444444"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(codexThreadRefDir(a.ID)), 0o755); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, extCodex, codexThreadRefDir(a.ID))

	// Grok: .grok -> external dir with session_id.
	extGrok := t.TempDir()
	extGrokSession := filepath.Join(extGrok, "session_id")
	if err := os.WriteFile(extGrokSession, []byte("019e58b1-5555-7202-9cff-1647e57116d5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, extGrok, filepath.Dir(grokSessionIDFile(dir)))

	msg := &Message{
		ID:        "msg_symlink",
		Role:      "user",
		Content:   "rewind",
		Timestamp: time.Now().Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); !errors.Is(err, errStateSymlinkRefused) {
		t.Fatalf("RewindToMessage err = %v, want errStateSymlinkRefused", err)
	}
	// Pre-check must fail before mutating the transcript so the user can fix
	// the symlink and retry on the same message.
	msgs, err := loadMessages(a.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].ID != msg.ID {
		t.Errorf("transcript mutated despite pre-check refusal: %+v", msgs)
	}
	for label, p := range map[string]string{
		"opencode": extPiSession,
		"codex":    extCodexMain,
		"grok":     extGrokSession,
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s external target was removed through symlink: %v", label, err)
		}
	}
}

// Rewind must not run memory sync (which could hydrate stale DB rows over
// files an active external turn is writing) while still reindexing messages
// so dropped turns leave FTS.
func TestRewindToMessage_SkipsMemorySyncAndReindexesMessages(t *testing.T) {
	mgr := newSealTestManager(t)
	a, err := mgr.Create(AgentConfig{Name: "rewindnosync"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)

	// Seed a synced diary row in the store, then empty memory/ on disk so a
	// memory sync would hydrate it back onto disk.
	diaryPath := filepath.Join(dir, "memory", "2026-12-04.md")
	if err := os.MkdirAll(filepath.Dir(diaryPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diaryPath, []byte("## 2026-12-04\n- 07:00 — old note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syncAgentMemoryHeld(context.Background(), getGlobalStore(), a.ID, silentLogger()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(diaryPath); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().Add(-2 * time.Minute).UTC()
	keep := &Message{ID: "msg_keep", Role: "user", Content: "keep_token_alpha", Timestamp: t0.Format(time.RFC3339)}
	drop := &Message{ID: "msg_drop", Role: "user", Content: "drop_token_omega", Timestamp: t0.Add(time.Minute).Format(time.RFC3339)}
	for _, msg := range []*Message{keep, drop} {
		if err := appendMessage(a.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	idx := mgr.getOrOpenIndex(a.ID)
	if idx == nil {
		t.Fatal("memory index nil")
	}
	if err := idx.Reindex(a.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.RewindToMessage(a.ID, drop.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(diaryPath); !os.IsNotExist(err) {
		t.Errorf("rewind ran memory sync and hydrated diary back to disk: %v", err)
	}
	if hits, err := idx.Search("drop_token_omega", 5); err != nil || len(hits) != 0 {
		t.Errorf("dropped message remained in FTS: hits=%v err=%v", hits, err)
	}
	if hits, err := idx.Search("keep_token_alpha", 5); err != nil || len(hits) == 0 {
		t.Errorf("kept message missing from FTS: hits=%v err=%v", hits, err)
	}
}

// When .grok is a real directory and only .grok/threads is a symlink, rewind
// must not traverse .grok/threads or modify native history, but must still
// remove .grok/session_id so the next main turn does not resume rewound turns.
func TestRewindToMessage_GrokKeyedDirSymlinkStillDropsMainRef(t *testing.T) {
	mgr := newSealTestManager(t)
	t.Setenv("GROK_HOME", t.TempDir())
	a, err := mgr.Create(AgentConfig{Name: "grokthreadsym"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)
	const mainID = "019e58b1-6666-7202-9cff-1647e57116d5"
	turn0 := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	turn1 := turn0.Add(5 * time.Minute)
	sessPath := filepath.Join(grokSessionDir(dir), mainID)
	grokSessionFixture(t, sessPath, turn0, turn1)
	writeGrokSessionIDFor(dir, "", mainID, silentLogger())

	extThreads := t.TempDir()
	extFile := filepath.Join(extThreads, "keep")
	if err := os.WriteFile(extFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, extThreads, grokThreadRefDir(dir))

	msg := &Message{
		ID:        "msg_grok_thread_sym",
		Role:      "user",
		Content:   "rewind",
		Timestamp: turn0.Add(-time.Minute).Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(grokSessionIDFile(dir)); !os.IsNotExist(err) {
		t.Errorf("grok main ref survived: %v", err)
	}
	if got := countLines(t, filepath.Join(sessPath, "chat_history.jsonl")); got != 34 {
		t.Errorf("grok session history modified: lines = %d, want 34", got)
	}
	if _, err := os.Stat(extFile); err != nil {
		t.Errorf("external file under symlinked threads dir disturbed: %v", err)
	}
}

// Even when a Grok main ref or Codex threads dir is unreadable, rewind must
// still drop the main ref while keeping native history intact.
func TestRewindToMessage_UnreadableMainRefsStillDropped(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod permissions not enforced")
	}
	mgr := newSealTestManager(t)
	codexRoot := t.TempDir()
	t.Setenv("CODEX_HOME", codexRoot)
	t.Setenv("GROK_HOME", t.TempDir())
	a, err := mgr.Create(AgentConfig{Name: "unreadablemain"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)

	// Grok: unreadable session_id (0o000), existing session dir.
	const grokID = "019e58b1-7777-7202-9cff-1647e57116d5"
	turn0 := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	turn1 := turn0.Add(5 * time.Minute)
	sessPath := filepath.Join(grokSessionDir(dir), grokID)
	grokSessionFixture(t, sessPath, turn0, turn1)
	writeGrokSessionIDFor(dir, "", grokID, silentLogger())
	grokRef := grokSessionIDFile(dir)
	if err := os.Chmod(grokRef, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(grokRef, 0o644) })

	// Codex: threads dir with 0o300 (write+exec, no read) so ReadDir fails
	// while removing main.json succeeds.
	const mainTID = "55555555-5555-4555-8555-555555555555"
	rolloutPath := filepath.Join(codexRoot, "sessions", "2026", "12", "04", "rollout-"+mainTID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rolloutPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rolloutPath, []byte(`{"type":"session"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCodexThreadRef(a.ID, "", codexThreadRef{ThreadID: mainTID, RolloutPath: rolloutPath}, silentLogger())
	refDir := codexThreadRefDir(a.ID)
	if err := os.Chmod(refDir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(refDir, 0o755) })

	// agy: unreadable conversation_id (0o000) must still be unlinked on rewind.
	writeAgyConversationID(dir, "", agyIDA, silentLogger())
	agyRef := agySessionIDFile(dir)
	if err := os.Chmod(agyRef, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(agyRef, 0o644) })

	msg := &Message{
		ID:        "msg_unreadable_refs",
		Role:      "user",
		Content:   "rewind",
		Timestamp: turn0.Add(-time.Minute).Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(grokRef); !os.IsNotExist(err) {
		t.Errorf("unreadable grok main ref survived: %v", err)
	}
	if got := countLines(t, filepath.Join(sessPath, "chat_history.jsonl")); got != 34 {
		t.Errorf("grok session history modified: lines = %d, want 34", got)
	}

	if _, err := os.Stat(agyRef); !os.IsNotExist(err) {
		t.Errorf("unreadable agy main ref survived: %v", err)
	}

	if err := os.Chmod(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if ref, _ := readCodexThreadRef(a.ID, ""); ref != nil {
		t.Errorf("codex main ref survived unlistable threads dir: %+v", ref)
	}
	if _, err := os.Stat(rolloutPath); err != nil {
		t.Errorf("codex rollout removed despite unlistable threads dir: %v", err)
	}
}

// Non-regular Grok ref files (e.g. symlink / FIFO) must be refused without
// opening them: a non-regular keyed ref preserves native history and drops
// only the main ref, and a non-regular main ref is unlinked directly.
func TestRewindToMessage_GrokNonRegularRefDoesNotRead(t *testing.T) {
	mgr := newSealTestManager(t)
	t.Setenv("GROK_HOME", t.TempDir())
	a, err := mgr.Create(AgentConfig{Name: "groknonreg"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)
	const mainID = "019e58b1-8888-7202-9cff-1647e57116d5"
	turn0 := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	turn1 := turn0.Add(5 * time.Minute)
	sessPath := filepath.Join(grokSessionDir(dir), mainID)
	grokSessionFixture(t, sessPath, turn0, turn1)
	writeGrokSessionIDFor(dir, "", mainID, silentLogger())

	// Plant a symlink inside .grok/threads pointing at a nonexistent target:
	// Lstat sees a symlink (non-regular), so it is treated as an uninspectable
	// keyed ref without following it.
	if err := os.MkdirAll(grokThreadRefDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(t.TempDir(), "elsewhere"), filepath.Join(grokThreadRefDir(dir), "key-sym"))

	msg := &Message{
		ID:        "msg_grok_nonreg",
		Role:      "user",
		Content:   "rewind",
		Timestamp: turn0.Add(-time.Minute).Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(grokSessionIDFile(dir)); !os.IsNotExist(err) {
		t.Errorf("grok main ref survived: %v", err)
	}
	if got := countLines(t, filepath.Join(sessPath, "chat_history.jsonl")); got != 34 {
		t.Errorf("grok session history modified despite non-regular keyed ref: lines = %d, want 34", got)
	}
}

// If removing the main Pi session ref fails, rewind must return
// an error rather than reporting success while leaving the old ref resumable.
func TestRewindToMessage_PiMainRefRemoveFailureReturnsError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod permissions not enforced")
	}
	mgr := newSealTestManager(t)
	a, err := mgr.Create(AgentConfig{Name: "pirefreadonly"})
	if err != nil {
		t.Fatal(err)
	}
	dir := agentDir(a.ID)
	if err := writePiSessionFileFor(dir, "", "2026-12-31T00-00-00-000Z_ro.jsonl"); err != nil {
		t.Fatal(err)
	}
	kojoDir := piKojoDir(piHome(dir))
	if err := os.Chmod(kojoDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(kojoDir, 0o755) })

	msg := &Message{
		ID:        "msg_pi_ro",
		Role:      "user",
		Content:   "rewind",
		Timestamp: time.Now().Format(time.RFC3339),
	}
	if err := appendMessage(a.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindToMessage(a.ID, msg.ID); !errors.Is(err, errMainRefRemoveFailed) {
		t.Fatalf("RewindToMessage err = %v, want errMainRefRemoveFailed", err)
	}
}
