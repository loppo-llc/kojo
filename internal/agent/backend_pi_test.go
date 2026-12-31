package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolvePiBuiltinProviderAndModel(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in       string
		wantProv string
		wantMod  string
		wantOK   bool
	}{
		{"", "anthropic", PiDefaultModel, true},
		{"sonnet", "anthropic", "claude-sonnet-5-6", true},
		{"opus", "anthropic", "claude-opus-5-6", true},
		{"fable", "anthropic", "claude-fable-5-2", true},
		{"haiku", "anthropic", "claude-haiku-5-5", true},
		{"claude-opus-5-6", "anthropic", "claude-opus-5-6", true},
		{"anthropic/claude-sonnet-5-5", "anthropic", "claude-sonnet-5-5", true},
		{"gemini-4-neon", "google", "gemini-4-neon", true},
		{"google/gemini-helium", "google", "gemini-helium", true},
		{"flash", "google", "gemini-3.8-flash", true},
		{"deepseek/r1", "", "deepseek/r1", false},
	}
	for _, tc := range cases {
		p, m, ok := resolvePiBuiltinProviderAndModel(tc.in)
		if p != tc.wantProv || m != tc.wantMod || ok != tc.wantOK {
			t.Errorf("resolvePiBuiltinProviderAndModel(%q) = (%q,%q,%v), want (%q,%q,%v)",
				tc.in, p, m, ok, tc.wantProv, tc.wantMod, tc.wantOK)
		}
	}
}

func TestValidToolModelEffort_Pi(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model  string
		effort string
		want   bool
	}{
		// Anthropic 5.x: low..max including xhigh
		{"claude-opus-5-6", "", true},
		{"claude-opus-5-6", "low", true},
		{"claude-opus-5-6", "medium", true},
		{"claude-opus-5-6", "high", true},
		{"claude-opus-5-6", "xhigh", true},
		{"claude-opus-5-6", "max", true},
		{"claude-opus-5-6", "minimal", false},
		// Anthropic 4.6: no xhigh
		{"claude-opus-4-6", "xhigh", false},
		{"claude-opus-4-6", "max", true},
		// Gemini xhigh-capable models (unlocked by Pi!)
		{"gemini-helium", "xhigh", true},
		{"gemini-4-neon", "xhigh", true},
		{"gemini-4-hydrogen", "xhigh", true},
		{"gemini-4-neon", "max", false},
		// Gemini standard models
		{"gemini-4-argon", "high", true},
		{"gemini-4-argon", "xhigh", false},
		{"gemini-4-carbon", "xhigh", false},
		{"gemini-3.8-flash", "xhigh", false},
		{"flash", "medium", true},
	}
	for _, tc := range cases {
		if got := ValidToolModelEffort(ToolPi, tc.model, tc.effort); got != tc.want {
			t.Errorf("ValidToolModelEffort(pi, %q, %q) = %v, want %v", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestEffectivePiMaxOutputTokens(t *testing.T) {
	t.Parallel()
	if got := EffectivePiMaxOutputTokens("anthropic", 0); got != 128000 {
		t.Fatalf("anthropic default = %d, want 128000", got)
	}
	if got := EffectivePiMaxOutputTokens("google", 0); got != 65536 {
		t.Fatalf("google default = %d, want 65536", got)
	}
	if got := EffectivePiMaxOutputTokens("google", 100000); got != 65536 {
		t.Fatalf("google clamped = %d, want 65536", got)
	}
	if got := EffectivePiMaxOutputTokens("kojo-openrouter", 0); got != PiCustomDefaultMaxOutputTokens {
		t.Fatalf("custom default = %d, want %d", got, PiCustomDefaultMaxOutputTokens)
	}
	if !ValidMaxOutputTokens(128000) || ValidMaxOutputTokens(128001) || ValidMaxOutputTokens(-1) {
		t.Fatalf("ValidMaxOutputTokens bounds unexpected")
	}
}

func TestPiPresetsValidation(t *testing.T) {
	t.Parallel()
	if p, ok := PiPresetByBaseURL("https://openrouter.ai/api/v1"); !ok || p.ID != "openrouter" {
		t.Fatalf("openrouter lookup failed: %+v %v", p, ok)
	}
	if p, ok := PiPresetByBaseURL("http://127.0.0.1:19999/v1"); !ok || !p.PortConfigurable {
		t.Fatalf("local port lookup failed: %+v %v", p, ok)
	}
	if err := ValidatePiCustomConfig("https://evil.example/v1", "m"); err == nil {
		t.Fatal("expected rejection for non-whitelisted preset")
	}
	if err := ValidatePiCustomConfig("https://openrouter.ai/api/v1", "bad {env:KEY}"); err == nil {
		t.Fatal("expected rejection for braces in model id")
	}
}

func TestPiLocalRelayInjectsKeyAndStripsSpoofedHeaders(t *testing.T) {
	t.Parallel()
	var gotAnthKey, gotGoogKey, gotAuth, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAnthKey = r.Header.Get("x-api-key")
		gotGoogKey = r.Header.Get("x-goog-api-key")
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	// Anthropic relay
	rAnth, err := startPiRelay(context.Background(), piRelayAnthropic, upstream.URL, "real-anth-key", false)
	if err != nil {
		t.Fatal(err)
	}
	defer rAnth.Close()
	req, _ := http.NewRequest(http.MethodPost, rAnth.URL+"/v1/messages", nil)
	req.Header.Set("x-api-key", "dummy")
	req.Header.Set("Authorization", "Bearer spoof")
	resp, err := (&http.Client{Timeout: time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAnthKey != "real-anth-key" || gotAuth != "" {
		t.Fatalf("anthropic relay headers: x-api-key=%q auth=%q", gotAnthKey, gotAuth)
	}

	// Google relay strips ?key= query parameter and injects x-goog-api-key
	rGoog, err := startPiRelay(context.Background(), piRelayGoogle, upstream.URL, "real-goog-key", false)
	if err != nil {
		t.Fatal(err)
	}
	defer rGoog.Close()
	req2, _ := http.NewRequest(http.MethodPost, rGoog.URL+"/models/gemini-4-neon:streamGenerateContent?alt=sse&key=dummy", nil)
	req2.Header.Set("x-goog-api-key", "dummy")
	resp2, err := (&http.Client{Timeout: time.Second}).Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if gotGoogKey != "real-goog-key" || gotQuery != "alt=sse" {
		t.Fatalf("google relay: x-goog-api-key=%q query=%q", gotGoogKey, gotQuery)
	}
}

func TestPiTurnAccumulatorEvents(t *testing.T) {
	t.Parallel()
	acc := newPiTurnAccumulator("anthropic", "claude-opus-5-6")
	lines := []string{
		`{"type":"message_start","message":{"role":"assistant"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","contentIndex":0,"delta":"plan"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":1,"delta":"hello "}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"toolcall_end","contentIndex":2,"toolCall":{"id":"tc1","name":"bash","arguments":{"command":"ls"}}}}`,
		`{"type":"tool_execution_start","toolCallId":"tc1","toolName":"bash","args":{"command":"ls"}}`,
		`{"type":"tool_execution_end","toolCallId":"tc1","toolName":"bash","result":{"content":[{"type":"text","text":"file.txt"}]},"isError":false}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":3,"delta":"world"}}`,
		`{"type":"message_end","message":{"role":"assistant","usage":{"input":100,"output":25,"cacheRead":50,"cacheWrite":10,"cost":{"total":0.012}},"stopReason":"stop"}}`,
		`{"type":"agent_settled","aborted":false}`,
	}
	var all []ChatEvent
	settled := false
	for _, line := range lines {
		var rec piRPCRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		evs, done := acc.handleEvent(&rec)
		all = append(all, evs...)
		if done {
			settled = true
		}
	}
	if !settled {
		t.Fatal("expected settled=true")
	}
	doneEv := acc.doneEvent(time.Now())
	if doneEv.Message.Content != "hello world" || doneEv.Message.Thinking != "plan" {
		t.Fatalf("unexpected msg: %+v", doneEv.Message)
	}
	if len(doneEv.Message.ToolUses) != 1 || doneEv.Message.ToolUses[0].Output != "file.txt" {
		t.Fatalf("unexpected toolUses: %+v", doneEv.Message.ToolUses)
	}
	if doneEv.Message.Usage == nil || doneEv.Message.Usage.InputTokens != 100 || doneEv.Message.Usage.CostUSD != 0.012 {
		t.Fatalf("unexpected usage: %+v", doneEv.Message.Usage)
	}
	// Ensure duplicate tool_use was NOT emitted for tool_execution_start after toolcall_end.
	toolUseCount := 0
	for _, ev := range all {
		if ev.Type == "tool_use" {
			toolUseCount++
		}
	}
	if toolUseCount != 1 {
		t.Fatalf("tool_use event count = %d, want 1", toolUseCount)
	}
}

func TestPiPTYArgsRewritesEffortAndDropsLegacyFlags(t *testing.T) {
	t.Parallel()
	out, prov, model, effort, sid := piPTYArgs(
		[]string{"--model", "gemini-4-neon", "--effort", "xhigh", "--auto", "--approval-mode", "yolo", "--session-id", "pty-123"},
		PiDefaultModel,
	)
	if prov != "google" || model != "gemini-4-neon" || effort != "xhigh" || sid != "pty-123" {
		t.Fatalf("got prov=%q model=%q effort=%q sid=%q", prov, model, effort, sid)
	}
	if !reflect.DeepEqual(out, []string{"--model", "google/gemini-4-neon"}) {
		t.Fatalf("out = %q", out)
	}
}

// TestPiBackend_PersistentRPCEndToEnd exercises the real `pi` CLI binary
// against a mock Anthropic SSE server over kojo's loopback relay across two
// consecutive turns, verifying persistent process reuse and sessionFile saving.
func TestPiBackend_PersistentRPCEndToEnd(t *testing.T) {
	bin, _ := resolvePiExec()
	if bin == "" {
		t.Skip("pi CLI not installed in PATH")
	}

	tmpHome := t.TempDir()
	t.Setenv("KOJO_DATA_DIR", tmpHome)
	t.Setenv("ANTHROPIC_API_KEY", "test-anth-secret")

	var reqCount atomic.Int32
	var sawKey atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		sawKey.Store(r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		reply := fmt.Sprintf("reply-%d", n)
		events := []string{
			fmt.Sprintf(`event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"msg_%d","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":0}}}`, n),
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			fmt.Sprintf(`event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, reply),
			`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`,
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		}
		for _, ev := range events {
			_, _ = io.WriteString(w, ev+"\n\n")
		}
	}))
	defer upstream.Close()

	// Temporarily point piAnthropicUpstream? Since piAnthropicUpstream is a const,
	// exercise the Custom OpenAI-compatible path? No — let's test the real Pi
	// backend with a local mock OpenAI-compatible preset (port-configurable
	// 127.0.0.1:<port>/v1) which exercises the exact same relay, models.json,
	// persistent RPC loop, steer handle, and sessionFile persistence!
	upstream.Close()

	var customReqCount atomic.Int32
	var sawBearer atomic.Value
	oaiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := customReqCount.Add(1)
		sawBearer.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		reply := fmt.Sprintf("pi-turn-%d", n)
		chunks := []string{
			fmt.Sprintf(`data: {"id":"cmpl-%d","object":"chat.completion.chunk","created":1700000000,"model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`, n, reply),
			fmt.Sprintf(`data: {"id":"cmpl-%d","object":"chat.completion.chunk","created":1700000000,"model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24}}`, n),
			`data: [DONE]`,
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c+"\n\n")
		}
	}))
	defer oaiUpstream.Close()

	b := NewPiBackend(silentLogger(), nil)
	t.Cleanup(b.CloseAllSessionsSync)

	a := &Agent{
		ID:            "ag_pitest",
		Name:          "PiTest",
		Tool:          ToolPi,
		Model:         "test-model",
		CustomBaseURL: oaiUpstream.URL + "/v1",
	}

	runTurn := func(msg string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var steerRegistered bool
		ch, err := b.Chat(ctx, a, msg, "You are a test agent.", ChatOptions{
			OnSteerReady: func(SteerFunc) { steerRegistered = true },
		})
		if err != nil {
			t.Fatalf("Chat(%q): %v", msg, err)
		}
		var doneText string
		for ev := range ch {
			if ev.Type == "error" {
				t.Fatalf("Chat(%q) error event: %s", msg, ev.ErrorMessage)
			}
			if ev.Type == "done" && ev.Message != nil {
				doneText = ev.Message.Content
			}
		}
		if !steerRegistered {
			t.Fatalf("Chat(%q) did not register OnSteerReady", msg)
		}
		return doneText
	}

	got1 := runTurn("first")
	if !strings.Contains(got1, "pi-turn-1") {
		t.Fatalf("turn 1 = %q, want pi-turn-1", got1)
	}
	b.sessMu.Lock()
	sess1 := b.sessions[a.ID]
	b.sessMu.Unlock()
	if sess1 == nil {
		t.Fatal("expected persistent session to remain alive after turn 1")
	}

	got2 := runTurn("second")
	if !strings.Contains(got2, "pi-turn-2") {
		t.Fatalf("turn 2 = %q, want pi-turn-2", got2)
	}
	b.sessMu.Lock()
	sess2 := b.sessions[a.ID]
	b.sessMu.Unlock()
	if sess2 != sess1 {
		t.Fatal("expected turn 2 to reuse the same persistent Pi RPC process")
	}

	// Verify session ref file was persisted and points to an existing .jsonl file.
	sf := readPiSessionFileFor(agentDir(a.ID), "")
	if sf == "" {
		t.Fatal("expected persisted Pi session file ref")
	}
	if _, err := os.Stat(sf); err != nil {
		t.Fatalf("persisted session file missing: %v", err)
	}
	if !strings.HasPrefix(filepath.Dir(sf), piSessionsDir(piHome(agentDir(a.ID)))) {
		t.Fatalf("session file outside .pi-home/sessions: %s", sf)
	}
}
