package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writePersistentFakeAgy installs a fake `agy` script in bin that stays alive
// reading NDJSON user lines from stdin until EOF. For each line it emits:
//   - init (on turn 1 only, matching real agy)
//   - step_update (agent_response DONE) with the current PID, rules content, and per-step usage
//   - result with cumulative usage across turns of this process
//
// It also appends its PID and argv to pidLog / argvLog on startup.
func writePersistentFakeAgy(t *testing.T, bin, convID, pidLog, argvLog string, withStepUsage bool) {
	t.Helper()
	stepUsageFlag := "0"
	if withStepUsage {
		stepUsageFlag = "1"
	}
	script := fmt.Sprintf(`#!/usr/bin/env python3
import glob, json, os, sys

conv_id = %q
pid_log = %q
argv_log = %q
with_step_usage = %q == "1"

with open(pid_log, "a") as f:
    f.write(f"{os.getpid()}\n")
with open(argv_log, "a") as f:
    f.write(json.dumps({"pid": os.getpid(), "argv": sys.argv[1:]}) + "\n")

turn = 0
cum_in = 0
cum_out = 0
cum_cache = 0
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    turn += 1
    msg = json.loads(raw).get("message", {}).get("content", "")
    rules = ""
    for p in sorted(glob.glob(".agents/rules/kojo-system-*.md")):
        with open(p) as rf:
            rules += rf.read()
    # Extract last non-empty line of rules for concise verification.
    rule_lines = [l.strip() for l in rules.splitlines() if l.strip()]
    rule_tail = rule_lines[-1] if rule_lines else ""

    if turn == 1:
        print(json.dumps({"event": "init", "conversation_id": conv_id}), flush=True)

    step_in = 100 * turn
    step_out = 10 * turn
    step_cache = 50 * turn
    cum_in += step_in
    cum_out += step_out
    cum_cache += step_cache

    reply = f"pid={os.getpid()} turn={turn} rule={rule_tail} msg={msg}"
    su = {
        "conversation_id": conv_id,
        "step_index": turn * 2 - 1,
        "state": "DONE",
        "step_type": "agent_response",
        "text_delta": reply,
    }
    if with_step_usage:
        su["usage"] = {
            "input_tokens": step_in,
            "output_tokens": step_out,
            "thinking_tokens": 0,
            "cache_read_tokens": step_cache,
        }
    print(json.dumps({"event": "step_update", "step_update": su}), flush=True)
    print(json.dumps({
        "event": "result",
        "result": {
            "conversation_id": conv_id,
            "status": "SUCCESS",
            "response": reply,
            "usage": {
                "input_tokens": cum_in,
                "output_tokens": cum_out,
                "thinking_tokens": 0,
                "cache_read_tokens": cum_cache,
            },
        },
    }), flush=True)
`, convID, pidLog, argvLog, stepUsageFlag)
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func collectAgyTurn(t *testing.T, ch <-chan ChatEvent) ChatEvent {
	t.Helper()
	var last ChatEvent
	deadline := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return last
			}
			last = e
		case <-deadline:
			t.Fatal("timed out waiting for agy turn")
		}
	}
}

func TestAgyPersistent_ReusesProcessAndRefreshesRules(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)

	a := &Agent{ID: "ag_agypersist1", Model: "gemini-4-carbon", Effort: "low"}

	ch1, err := b.Chat(context.Background(), a, "first", "PROMPT\nRULE_V1", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done1 := collectAgyTurn(t, ch1)
	if done1.Type != "done" || done1.Message == nil {
		t.Fatalf("turn 1 = %+v", done1)
	}
	if !strings.Contains(done1.Message.Content, "turn=1 rule=RULE_V1 msg=first") {
		t.Errorf("turn 1 content = %q", done1.Message.Content)
	}
	if done1.Usage == nil || done1.Usage.InputTokens != 100 || done1.Usage.OutputTokens != 10 || done1.Usage.CacheReadInputTokens != 50 {
		t.Errorf("turn 1 usage = %+v", done1.Usage)
	}
	if !b.HasLiveSession(a.ID) {
		t.Fatal("expected live persistent session after turn 1")
	}

	// Second turn updates the shared rules without changing model/effort/MCP:
	// must reuse the exact same process and deliver updated rules.
	ch2, err := b.Chat(context.Background(), a, "second", "PROMPT\nRULE_V2", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done2 := collectAgyTurn(t, ch2)
	if done2.Type != "done" || done2.Message == nil {
		t.Fatalf("turn 2 = %+v", done2)
	}
	if !strings.Contains(done2.Message.Content, "turn=2 rule=RULE_V2 msg=second") {
		t.Errorf("turn 2 content = %q", done2.Message.Content)
	}
	// Per-turn usage from step_update (not cumulative 300/30/150).
	if done2.Usage == nil || done2.Usage.InputTokens != 200 || done2.Usage.OutputTokens != 20 || done2.Usage.CacheReadInputTokens != 100 {
		t.Errorf("turn 2 usage = %+v, want per-turn 200/20/100", done2.Usage)
	}

	pids := readLines(t, pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 spawned agy process across 2 turns, got %d: %v", len(pids), pids)
	}

	// Closing synchronously shuts down the process and releases the ephemeral agent def.
	b.CloseSessionSync(a.ID)
	if b.HasLiveSession(a.ID) {
		t.Fatal("session still live after CloseSessionSync")
	}
	name := agyAgentName(agyAgentDefBody(""))
	if _, err := os.Stat(filepath.Dir(agyAgentDefPath(agentDir(a.ID), name))); !os.IsNotExist(err) {
		t.Errorf("ephemeral agent def survived close: %v", err)
	}
}

func TestAgyPersistent_FallbackUsageDeltaWithoutStepUsage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, false)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)
	a := &Agent{ID: "ag_agydelta"}

	ch1, err := b.Chat(context.Background(), a, "one", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d1 := collectAgyTurn(t, ch1)
	if d1.Usage == nil || d1.Usage.InputTokens != 100 || d1.Usage.OutputTokens != 10 {
		t.Fatalf("turn 1 usage = %+v", d1.Usage)
	}

	ch2, err := b.Chat(context.Background(), a, "two", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d2 := collectAgyTurn(t, ch2)
	// Cumulative result was 300/30/150; delta against turn 1 (100/10/50) is 200/20/100.
	if d2.Usage == nil || d2.Usage.InputTokens != 200 || d2.Usage.OutputTokens != 20 || d2.Usage.CacheReadInputTokens != 100 {
		t.Fatalf("turn 2 delta usage = %+v, want 200/20/100", d2.Usage)
	}
	if pids := readLines(t, pidLog); len(pids) != 1 {
		t.Fatalf("expected 1 process, got %v", pids)
	}
}

func TestAgyPersistent_RespawnsOnModelEffortOrMCPChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)
	a := &Agent{ID: "ag_agyrespawn", Model: "gemini-4-carbon", Effort: "low"}

	run := func(opts ChatOptions) ChatEvent {
		t.Helper()
		ch, err := b.Chat(context.Background(), a, "hi", "SYS", opts)
		if err != nil {
			t.Fatal(err)
		}
		d := collectAgyTurn(t, ch)
		if d.Type != "done" {
			t.Fatalf("unexpected event: %+v", d)
		}
		return d
	}

	run(ChatOptions{})
	if got := len(readLines(t, pidLog)); got != 1 {
		t.Fatalf("after turn 1: spawns = %d", got)
	}

	// Change model -> respawn with --conversation agyIDA.
	a.Model = "gemini-4-neon"
	run(ChatOptions{})
	if got := len(readLines(t, pidLog)); got != 2 {
		t.Fatalf("after model change: spawns = %d, want 2", got)
	}
	argLines := readLines(t, argvLog)
	var rec struct {
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal([]byte(argLines[1]), &rec); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(rec.Argv, " ")
	if !strings.Contains(joined, "--conversation "+agyIDA) || !strings.Contains(joined, "--model gemini-4-neon") {
		t.Errorf("respawn argv = %q", joined)
	}

	// Change effort -> respawn.
	a.Effort = "high"
	run(ChatOptions{})
	if got := len(readLines(t, pidLog)); got != 3 {
		t.Fatalf("after effort change: spawns = %d, want 3", got)
	}

	// Change MCP config -> respawn without blocking on old hold.
	run(ChatOptions{MCPServers: map[string]mcpServerEntry{"kojo": {URL: "http://127.0.0.1:8081/mcp"}}})
	if got := len(readLines(t, pidLog)); got != 4 {
		t.Fatalf("after MCP change: spawns = %d, want 4", got)
	}
}

func TestAgyPersistent_EvictsIdleSessionOnConflictingPerTurnMCP(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)
	a := &Agent{ID: "ag_agyevict"}

	ch1, err := b.Chat(context.Background(), a, "main", "SYS", ChatOptions{
		MCPServers: map[string]mcpServerEntry{"s1": {URL: "http://127.0.0.1:1/mcp"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch1)
	if !b.HasLiveSession(a.ID) {
		t.Fatal("expected live main session")
	}

	// A keyed (thread) turn needs a different MCP config; it must evict the idle
	// persistent session instead of deadlocking on holdAgyWorkspace.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch2, err := b.Chat(ctx, a, "thread", "SYS", ChatOptions{
		SessionKey: "ag_agyevict:slack:C1:1",
		MCPServers: map[string]mcpServerEntry{"s2": {URL: "http://127.0.0.1:2/mcp"}},
	})
	if err != nil {
		t.Fatalf("thread turn with conflicting MCP failed: %v", err)
	}
	d2 := collectAgyTurn(t, ch2)
	if d2.Type != "done" {
		t.Fatalf("thread turn event = %+v", d2)
	}
	if b.HasLiveSession(a.ID) {
		t.Error("conflicting idle main session should have been evicted")
	}
}

func TestAgyPersistent_RespawnsOnContextThresholdReset(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)
	a := &Agent{ID: "ag_agyresetlive"}

	ch1, err := b.Chat(context.Background(), a, "first", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch1)
	oldDB := seedAgyConversation(t, agyIDA)
	writeAgyTranscript(t, agyIDA, time.Hour, agyPlanner(2000, 200000))

	// Next automated turn triggers idle-aware reset: live process must exit,
	// old conversation DB must be dropped, and new process spawns fresh (no --conversation).
	ch2, err := b.Chat(context.Background(), a, "second", "SYS", ChatOptions{AutomatedTrigger: true})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch2)

	if pids := readLines(t, pidLog); len(pids) != 2 {
		t.Fatalf("expected respawn after threshold reset, spawns = %v", pids)
	}
	argLines := readLines(t, argvLog)
	if strings.Contains(argLines[1], "--conversation") {
		t.Errorf("reset respawn still passed --conversation: %s", argLines[1])
	}
	if _, err := os.Stat(oldDB); !os.IsNotExist(err) {
		t.Errorf("old conversation DB survived reset: %v", err)
	}
}

func TestAgyPersistent_CancelTerminatesAndNextTurnResumes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	// Script that emits partial text then stalls on turn 1 when msg contains "STALL",
	// and responds normally otherwise.
	script := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, sys, time

conv_id = %q
with open(%q, "a") as f:
    f.write(f"{os.getpid()}\n")
with open(%q, "a") as f:
    f.write(" ".join(sys.argv[1:]) + "\n")

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw).get("message", {}).get("content", "")
    print(json.dumps({"event": "init", "conversation_id": conv_id}), flush=True)
    print(json.dumps({"event": "step_update", "step_update": {"conversation_id": conv_id, "step_index": 1, "state": "ACTIVE", "step_type": "agent_response", "text_delta": "partial"}}), flush=True)
    if "STALL" in msg:
        time.sleep(60)
    print(json.dumps({"event": "step_update", "step_update": {"conversation_id": conv_id, "step_index": 1, "state": "DONE", "step_type": "agent_response", "text_delta": "-done"}}), flush=True)
    print(json.dumps({"event": "result", "result": {"conversation_id": conv_id, "status": "SUCCESS", "response": "partial-done"}}), flush=True)
`, agyIDA, pidLog, argvLog)
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)
	a := &Agent{ID: "ag_agycancel"}

	// Turn 0 establishes conversation ID on disk.
	ch0, err := b.Chat(context.Background(), a, "ok", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch0)

	// Turn 1 stalls mid-response; cancel it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch1, err := b.Chat(ctx, a, "STALL", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var gotText bool
	var final ChatEvent
	for e := range ch1 {
		if e.Type == "text" && e.Delta == "partial" && !gotText {
			gotText = true
			cancel()
		}
		final = e
	}
	if !gotText {
		t.Fatal("never saw partial text before cancel")
	}
	if final.Type != "done" || final.ErrorMessage != ErrMsgCancelled || final.Message == nil || final.Message.Content != "partial" {
		t.Fatalf("cancel terminal event = %+v", final)
	}
	if b.HasLiveSession(a.ID) {
		t.Fatal("cancelled session should be removed from pool")
	}

	// Turn 2 respawns and resumes the saved conversation.
	ch2, err := b.Chat(context.Background(), a, "after", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d2 := collectAgyTurn(t, ch2)
	if d2.Type != "done" || d2.Message == nil || d2.Message.Content != "partial-done" {
		t.Fatalf("post-cancel turn = %+v", d2)
	}
	argvs := readLines(t, argvLog)
	if len(argvs) != 2 || !strings.Contains(argvs[1], "--conversation "+agyIDA) {
		t.Fatalf("post-cancel argv = %v", argvs)
	}
}

func TestAgyPersistent_IdleReap(t *testing.T) {
	orig := agySessionIdleTimeout
	agySessionIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { agySessionIdleTimeout = orig })

	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	t.Cleanup(b.CloseAllSessionsSync)
	a := &Agent{ID: "ag_agyreap"}

	ch1, err := b.Chat(context.Background(), a, "one", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch1)
	if !b.HasLiveSession(a.ID) {
		t.Fatal("expected live session")
	}

	deadline := time.Now().Add(3 * time.Second)
	for b.HasLiveSession(a.ID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if b.HasLiveSession(a.ID) {
		t.Fatal("idle session was not reaped")
	}

	// Next turn spawns a fresh process resuming agyIDA.
	ch2, err := b.Chat(context.Background(), a, "two", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch2)
	if pids := readLines(t, pidLog); len(pids) != 2 {
		t.Fatalf("expected 2 spawns across idle reap, got %v", pids)
	}
}

func TestAgyPersistent_UnsolicitedBackgroundTurn(t *testing.T) {
	bgCh := make(chan (<-chan ChatEvent), 1)
	b := NewAgyBackend(silentLogger())
	b.SetBackgroundTurnHandler(func(agentID string, events <-chan ChatEvent, _ AnswerFunc, _ func()) {
		bgCh <- events
	})
	pr, pw := io.Pipe()
	procCtx, procCancel := context.WithCancel(context.Background())
	t.Cleanup(procCancel)
	s := &agyPersistentSession{
		b:            b,
		agentID:      "ag_agybg",
		dir:          t.TempDir(),
		logger:       silentLogger(),
		fingerprint:  "fp",
		procCtx:      procCtx,
		procCancel:   procCancel,
		stdinW:       &agyStdinWriter{w: nopWriteCloser{io.Discard}},
		state:        sessIdle,
		lastActivity: time.Now(),
	}
	b.sessions[s.agentID] = s
	go s.readLoop(pr)

	io.WriteString(pw, `{"event":"init","conversation_id":"`+agyIDA+`"}`+"\n")
	io.WriteString(pw, `{"event":"step_update","step_update":{"conversation_id":"`+agyIDA+`","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"background finished"}}`+"\n")
	io.WriteString(pw, `{"event":"result","result":{"conversation_id":"`+agyIDA+`","status":"SUCCESS","response":"background finished"}}`+"\n")

	var events <-chan ChatEvent
	select {
	case events = <-bgCh:
	case <-time.After(3 * time.Second):
		t.Fatal("background turn handler not invoked")
	}
	done := collectAgyTurn(t, events)
	if done.Type != "done" || done.Message == nil || done.Message.Content != "background finished" {
		t.Fatalf("unsolicited done = %+v", done)
	}
	pw.Close()
}

func TestAgyPersistent_DisabledByEnv(t *testing.T) {
	t.Setenv("KOJO_PERSISTENT_SESSIONS", "0")
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := NewAgyBackend(silentLogger())
	a := &Agent{ID: "ag_agyephemeral"}

	for _, msg := range []string{"one", "two"} {
		ch, err := b.Chat(context.Background(), a, msg, "SYS", ChatOptions{})
		if err != nil {
			t.Fatal(err)
		}
		collectAgyTurn(t, ch)
	}
	if b.HasLiveSession(a.ID) {
		t.Fatal("expected no persistent session when KOJO_PERSISTENT_SESSIONS=0")
	}
	if pids := readLines(t, pidLog); len(pids) != 2 {
		t.Fatalf("expected 2 separate processes when disabled, got %v", pids)
	}
}

func TestAgyPersistent_ManagerResetClosesLiveSession(t *testing.T) {
	mgr := newSealTestManager(t)
	bin := t.TempDir()
	pidLog := filepath.Join(bin, "pids")
	argvLog := filepath.Join(bin, "argvs")
	writePersistentFakeAgy(t, bin, agyIDA, pidLog, argvLog, true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	a, err := mgr.Create(AgentConfig{Name: "agylive", Tool: ToolGeminiAgy})
	if err != nil {
		t.Fatal(err)
	}
	ab := mgr.backends[ToolGeminiAgy].(*AgyBackend)
	t.Cleanup(ab.CloseAllSessionsSync)

	ch, err := ab.Chat(context.Background(), a, "hi", "SYS", ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	collectAgyTurn(t, ch)
	if !ab.HasLiveSession(a.ID) {
		t.Fatal("expected live session before ResetSession")
	}
	if err := mgr.ResetSession(a.ID); err != nil {
		t.Fatal(err)
	}
	if ab.HasLiveSession(a.ID) {
		t.Fatal("live agy session survived ResetSession")
	}
}
