package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

type threadSpawnTestEnv struct {
	s       *Server
	agentID string
	tm      *agent.ThreadManager

	mu      sync.Mutex
	active  map[string]bool
	prompts []string
	spawned int // 201 responses for WebUI spawns, each starting a turn
}

func newThreadSpawnTestEnv(t *testing.T) *threadSpawnTestEnv {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", "")

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	mgr, err := agent.NewManager(logger)
	if err != nil {
		t.Fatalf("agent.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	disableCron := ""
	a, err := mgr.Create(agent.AgentConfig{Name: "Alice", Tool: "claude", CronExpr: &disableCron})
	if err != nil {
		t.Fatal(err)
	}
	tm := agent.NewThreadManager(mgr, logger)
	mgr.SetThreadManager(tm)

	env := &threadSpawnTestEnv{agentID: a.ID, tm: tm, active: map[string]bool{}}
	tm.SetOneShotForTesting(func(ctx context.Context, agentID, msg string, opts agent.OneShotOpts) (<-chan agent.ChatEvent, error) {
		env.mu.Lock()
		env.prompts = append(env.prompts, msg)
		env.mu.Unlock()
		ch := make(chan agent.ChatEvent)
		close(ch)
		return ch, nil
	})
	env.s = &Server{agents: mgr, threads: tm, logger: logger}
	// Let spawned turns finish writing before the temp dirs go away: each
	// has reached the stub once its prompt is recorded, and is done once its
	// thread is no longer busy.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			env.mu.Lock()
			started := len(env.prompts) >= env.spawned
			env.mu.Unlock()
			busy := false
			for _, th := range tm.ListForAgent(a.ID) {
				busy = busy || tm.ThreadBusy(th.ID)
			}
			if started && !busy {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	prev := threadSpawnCallerActive
	threadSpawnCallerActive = func(_ *Server, agentID, key string) bool {
		env.mu.Lock()
		defer env.mu.Unlock()
		return agentID == env.agentID && env.active[key]
	}
	t.Cleanup(func() { threadSpawnCallerActive = prev })
	return env
}

func (e *threadSpawnTestEnv) setActive(key string) {
	e.mu.Lock()
	e.active[key] = true
	e.mu.Unlock()
}

func (e *threadSpawnTestEnv) promptCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.prompts)
}

func (e *threadSpawnTestEnv) call(p auth.Principal, sessionKey, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+e.agentID+"/thread-spawn", strings.NewReader(body))
	r.SetPathValue("id", e.agentID)
	if sessionKey != "" {
		r.Header.Set(modelSwitchKeyHeader, sessionKey)
	}
	r = r.WithContext(auth.WithPrincipal(r.Context(), p))
	rr := httptest.NewRecorder()
	e.s.handleAgentThreadSpawn(rr, r)
	if rr.Code == http.StatusCreated && strings.Contains(rr.Body.String(), `"surface":"webui"`) {
		e.mu.Lock()
		e.spawned++
		e.mu.Unlock()
	}
	return rr
}

func (e *threadSpawnTestEnv) self() auth.Principal {
	return auth.Principal{Role: auth.RoleAgent, AgentID: e.agentID}
}

const threadSpawnTestBody = `{"title":"Build the PR","brief":"Open a PR for branch foo."}`

func TestThreadSpawnHandler_RejectsBadCallersAndRequests(t *testing.T) {
	env := newThreadSpawnTestEnv(t)
	env.setActive("")

	if rr := env.call(auth.Principal{Role: auth.RoleAgent, AgentID: "ag_other"}, "", threadSpawnTestBody); rr.Code != http.StatusForbidden {
		t.Errorf("other agent: %d", rr.Code)
	}
	if rr := env.call(auth.Principal{Role: auth.RoleOwner}, "", threadSpawnTestBody); rr.Code != http.StatusForbidden {
		t.Errorf("owner: %d", rr.Code)
	}
	for name, body := range map[string]string{
		"missing title":  `{"brief":"x"}`,
		"blank brief":    `{"title":"t","brief":"   "}`,
		"two-line title": `{"title":"a\nb","brief":"x"}`,
		"long title":     `{"title":"` + strings.Repeat("あ", agent.ThreadSpawnTitleLimit+1) + `","brief":"x"}`,
		"long brief":     `{"title":"t","brief":"` + strings.Repeat("x", agent.ThreadSpawnBriefLimit+1) + `"}`,
		"unknown field":  `{"title":"t","brief":"x","extra":1}`,
		"not json":       `nope`,
	} {
		if rr := env.call(env.self(), "", body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
	}
	// A key with no turn running in it.
	if rr := env.call(env.self(), "thread:th_nope", threadSpawnTestBody); rr.Code != http.StatusConflict || extErrorCode(t, rr) != "caller_not_active" {
		t.Errorf("inactive caller: %d %s", rr.Code, rr.Body.String())
	}
	// A surface spawn does not know.
	key := env.agentID + ":ext.demo:k"
	env.setActive(key)
	if rr := env.call(env.self(), key, threadSpawnTestBody); rr.Code != http.StatusBadRequest || extErrorCode(t, rr) != "unsupported_surface" {
		t.Errorf("unsupported surface: %d %s", rr.Code, rr.Body.String())
	}
	if env.promptCount() != 0 {
		t.Fatal("a rejected request started a turn")
	}
}

func TestThreadSpawnHandler_MainChatSpawnsWebUIThreadAndBlocksNesting(t *testing.T) {
	env := newThreadSpawnTestEnv(t)
	env.setActive("")

	rr := env.call(env.self(), "", threadSpawnTestBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("spawn: %d %s", rr.Code, rr.Body.String())
	}
	var res threadSpawnResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Surface != "webui" || res.ThreadID == "" || res.Path != "/threads/"+res.ThreadID || res.Title != "Build the PR" || res.SessionKey == "" {
		t.Fatalf("response = %+v", res)
	}
	waitFor(t, "the spawned turn", func() bool { return env.promptCount() == 1 })
	env.mu.Lock()
	prompt := env.prompts[0]
	env.mu.Unlock()
	if !strings.HasPrefix(prompt, "[system message]\n") || !strings.Contains(prompt, "Open a PR for branch foo.") || !strings.Contains(prompt, "-source.md`") {
		t.Fatalf("prompt = %q", prompt)
	}
	msgs, _, _, err := env.tm.Messages(res.ThreadID, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 || !strings.HasPrefix(msgs[0].Content, "🧵 メインチャット から分岐したスレッドです。") {
		t.Fatalf("marker = %+v", msgs)
	}
	if !agent.IsSpawnedThreadSession(env.agentID, res.SessionKey) {
		t.Fatal("spawned session not recorded")
	}

	// The spawned thread, now running a turn, may not spawn again.
	env.setActive(res.SessionKey)
	if rr := env.call(env.self(), res.SessionKey, threadSpawnTestBody); rr.Code != http.StatusConflict || extErrorCode(t, rr) != "nested_spawn" {
		t.Fatalf("nested spawn: %d %s", rr.Code, rr.Body.String())
	}
}

func TestThreadSpawnHandler_WebUIThreadSourceIsNamed(t *testing.T) {
	env := newThreadSpawnTestEnv(t)
	src, err := env.tm.Create(env.agentID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.tm.Rename(context.Background(), src.ID, "調査", ""); err != nil {
		t.Fatal(err)
	}
	env.setActive(src.SessionKey)

	rr := env.call(env.self(), src.SessionKey, threadSpawnTestBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("spawn: %d %s", rr.Code, rr.Body.String())
	}
	var res threadSpawnResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	msgs, _, _, err := env.tm.Messages(res.ThreadID, 10, "")
	if err != nil || len(msgs) == 0 || !strings.HasPrefix(msgs[0].Content, "🧵 スレッド「調査」 から分岐したスレッドです。") {
		t.Fatalf("marker = %+v err=%v", msgs, err)
	}
}

func TestThreadSpawnHandler_RateLimited(t *testing.T) {
	env := newThreadSpawnTestEnv(t)
	env.setActive("")
	for i := 0; i < threadSpawnRateLimit; i++ {
		if rr := env.call(env.self(), "", threadSpawnTestBody); rr.Code != http.StatusCreated {
			t.Fatalf("spawn %d: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if rr := env.call(env.self(), "", threadSpawnTestBody); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("over the limit: %d", rr.Code)
	}
}

func TestThreadSpawnLimiter_WindowAndGiveBack(t *testing.T) {
	var l threadSpawnLimiter
	now := time.Now()
	var giveBacks []func()
	for i := 0; i < threadSpawnRateLimit; i++ {
		g, ok := l.take("a", now.Add(time.Duration(i)*time.Millisecond))
		if !ok {
			t.Fatalf("take %d refused", i)
		}
		giveBacks = append(giveBacks, g)
	}
	if _, ok := l.take("a", now.Add(time.Second)); ok {
		t.Fatal("over the limit accepted")
	}
	if _, ok := l.take("b", now); !ok {
		t.Fatal("limit leaked across agents")
	}
	giveBacks[2]()
	if _, ok := l.take("a", now.Add(time.Second)); !ok {
		t.Fatal("given-back slot not reusable")
	}
	if _, ok := l.take("a", now.Add(threadSpawnRateWindow+time.Second)); !ok {
		t.Fatal("window did not expire")
	}
}

func TestThreadSpawnHandler_Slack(t *testing.T) {
	env := newThreadSpawnTestEnv(t)
	base, backend := newExtChatTestServer(t)
	env.s.extensions = base.extensions
	env.s.extensionChatBackend = backend
	srcKey := env.agentID + ":slack:C1:1.2"
	env.setActive(srcKey)

	// No stream: the package is not there to open the thread.
	if rr := env.call(env.self(), srcKey, threadSpawnTestBody); rr.Code != http.StatusServiceUnavailable || extErrorCode(t, rr) != "slack_unavailable" {
		t.Fatalf("no stream: %d %s", rr.Code, rr.Body.String())
	}

	srv := newExtEventsHTTP(t, env.s)
	c := connectExtEvents(t, srv, extensionSlackPackageID, env.agentID)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- env.call(env.self(), srcKey, threadSpawnTestBody) }()
	evt := c.expect("thread_spawn")
	if evt.SessionKey != "C1:1.2" || evt.Title != "Build the PR" || !strings.Contains(evt.Prompt, "Open a PR for branch foo.") || evt.RequestID == "" {
		t.Fatalf("thread_spawn = %+v", evt)
	}
	ack, _ := json.Marshal(extensionChatHandoffAckRequest{RequestID: evt.RequestID, Result: json.RawMessage(`{"sessionKey":"C1:9.9","url":"https://slack.example/p9"}`)})
	if rr := extChatCall(env.s.handleExtensionChatHandoffAck, slackExtPrincipal(env.agentID), "POST", "/x", string(ack), map[string]string{"id": env.agentID}); rr.Code != http.StatusOK {
		t.Fatalf("ack: %d %s", rr.Code, rr.Body.String())
	}
	rr := <-done
	if rr.Code != http.StatusCreated {
		t.Fatalf("spawn: %d %s", rr.Code, rr.Body.String())
	}
	var res threadSpawnResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	newKey := env.agentID + ":slack:C1:9.9"
	if res.Surface != "slack" || res.SessionKey != newKey || res.URL != "https://slack.example/p9" {
		t.Fatalf("response = %+v", res)
	}
	if !agent.IsSpawnedThreadSession(env.agentID, newKey) {
		t.Fatal("spawned Slack session not recorded")
	}
	slots := func() int {
		env.s.threadSpawns.mu.Lock()
		defer env.s.threadSpawns.mu.Unlock()
		return len(env.s.threadSpawns.recent[env.agentID])
	}
	if n := slots(); n != 1 {
		t.Fatalf("rate-limit slots after one spawn = %d, want 1", n)
	}

	// The package refuses: its error comes back and nothing is recorded.
	go func() { done <- env.call(env.self(), srcKey, threadSpawnTestBody) }()
	evt = c.expect("thread_spawn")
	ack, _ = json.Marshal(extensionChatHandoffAckRequest{RequestID: evt.RequestID, Error: "channel archived"})
	extChatCall(env.s.handleExtensionChatHandoffAck, slackExtPrincipal(env.agentID), "POST", "/x", string(ack), map[string]string{"id": env.agentID})
	if rr := <-done; rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "channel archived") {
		t.Fatalf("refused: %d %s", rr.Code, rr.Body.String())
	}
	if n := slots(); n != 1 {
		t.Fatalf("a refused spawn kept its rate-limit slot (%d)", n)
	}

	// An ack without a usable session key is a failure, not a success.
	go func() { done <- env.call(env.self(), srcKey, threadSpawnTestBody) }()
	evt = c.expect("thread_spawn")
	ack, _ = json.Marshal(extensionChatHandoffAckRequest{RequestID: evt.RequestID})
	extChatCall(env.s.handleExtensionChatHandoffAck, slackExtPrincipal(env.agentID), "POST", "/x", string(ack), map[string]string{"id": env.agentID})
	if rr := <-done; rr.Code != http.StatusBadGateway {
		t.Fatalf("no result: %d %s", rr.Code, rr.Body.String())
	}
	if n := slots(); n != 2 {
		t.Fatalf("an unclear spawn gave back its rate-limit slot (%d)", n)
	}

	// The spawned Slack thread cannot spawn again.
	env.setActive(newKey)
	if rr := env.call(env.self(), newKey, threadSpawnTestBody); rr.Code != http.StatusConflict || extErrorCode(t, rr) != "nested_spawn" {
		t.Fatalf("nested: %d %s", rr.Code, rr.Body.String())
	}
}

func TestThreadSpawnHandler_UnrecordedSessionCannotSpawn(t *testing.T) {
	env := newThreadSpawnTestEnv(t)
	key := env.agentID + ":slack:C1:9.9"
	env.setActive(key)
	env.s.threadSpawns.markUnrecorded(key)
	if rr := env.call(env.self(), key, threadSpawnTestBody); rr.Code != http.StatusConflict || extErrorCode(t, rr) != "nested_spawn" {
		t.Fatalf("unrecorded spawned session: %d %s", rr.Code, rr.Body.String())
	}
}
