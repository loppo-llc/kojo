package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

func TestHandleCreateThread(t *testing.T) {
	srv, _, group, _ := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID

	mk := func(body string, p auth.Principal) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/threads", strings.NewReader(body))
		rr := httptest.NewRecorder()
		srv.handleCreateThread(rr, authedRequest(req, p))
		return rr
	}

	rr := mk(`{"agentId":"`+aliceID+`"}`, auth.Principal{Role: auth.RoleOwner})
	if rr.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var t1 agent.Thread
	readJSONResponse(t, rr, &t1)
	if t1.AgentID != aliceID || !strings.HasPrefix(t1.ID, "th_") || t1.SessionKey != "thread:"+t1.ID {
		t.Fatalf("thread = %+v", t1)
	}

	// Second call must create a DISTINCT thread (no dedup).
	rr = mk(`{"agentId":"`+aliceID+`"}`, auth.Principal{Role: auth.RoleOwner})
	if rr.Code != http.StatusCreated {
		t.Fatalf("second status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var t2 agent.Thread
	readJSONResponse(t, rr, &t2)
	if t2.ID == t1.ID {
		t.Errorf("threads deduped: both have id %s", t1.ID)
	}

	// Agents cannot create threads at all (Owner-only).
	rr = mk(`{"agentId":"`+aliceID+`"}`, auth.Principal{Role: auth.RoleAgent, AgentID: aliceID})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("agent create thread status = %d, want 403, body = %s", rr.Code, rr.Body.String())
	}
}

func getThreadLiveRequest(threadID string, p auth.Principal) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/"+threadID+"/live", nil)
	req.SetPathValue("id", threadID)
	return authedRequest(req, p)
}

func TestHandleGetThreadLive_InactiveAndAuthAndNotFound(t *testing.T) {
	srv, _, group, _ := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID
	th, err := srv.threads.Create(aliceID)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv.handleGetThreadLive(rr, getThreadLiveRequest(th.ID, auth.Principal{Role: auth.RoleOwner}))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	readJSONResponse(t, rr, &resp)
	if active, _ := resp["active"].(bool); active || len(resp) != 1 {
		t.Fatalf("inactive response = %+v", resp)
	}

	// Agents are forbidden from accessing thread routes.
	rr = httptest.NewRecorder()
	srv.handleGetThreadLive(rr, getThreadLiveRequest(th.ID, auth.Principal{Role: auth.RoleAgent, AgentID: aliceID}))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("agent status = %d, want 403", rr.Code)
	}

	rr = httptest.NewRecorder()
	srv.handleGetThreadLive(rr, getThreadLiveRequest("th_missing", auth.Principal{Role: auth.RoleOwner}))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("not found status = %d", rr.Code)
	}
}

type liveThreadStub struct {
	release chan struct{}
}

func (s *liveThreadStub) fn(ctx context.Context, agentID, userMessage string, opts agent.OneShotOpts) (<-chan agent.ChatEvent, error) {
	ch := make(chan agent.ChatEvent)
	go func() {
		defer close(ch)
		ch <- agent.ChatEvent{Type: "status", Status: "thinking"}
		ch <- agent.ChatEvent{Type: "thinking", Delta: "considering"}
		ch <- agent.ChatEvent{Type: "tool_use", ToolUseID: "tu_1", ToolName: "shell", ToolInput: `{"cmd":"ls"}`}
		ch <- agent.ChatEvent{Type: "tool_result", ToolUseID: "tu_1", ToolName: "shell", ToolOutput: "ok"}
		ch <- agent.ChatEvent{Type: "text", Delta: "partial reply"}
		<-s.release
		ch <- agent.ChatEvent{Type: "done", Message: &agent.Message{Content: "partial reply"}}
	}()
	return ch, nil
}

func TestHandleGetThreadLive_ActiveSnapshotThenClears(t *testing.T) {
	srv, _, group, _ := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID

	stub := &liveThreadStub{release: make(chan struct{})}
	srv.threads.SetOneShotForTesting(stub.fn)

	th, err := srv.threads.Create(aliceID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.threads.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}

	var resp struct {
		Active   bool            `json:"active"`
		Status   string          `json:"status"`
		Thinking string          `json:"thinking"`
		Text     string          `json:"text"`
		ToolUses []agent.ToolUse `json:"toolUses"`
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rr := httptest.NewRecorder()
		srv.handleGetThreadLive(rr, getThreadLiveRequest(th.ID, auth.Principal{Role: auth.RoleOwner}))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		readJSONResponse(t, rr, &resp)
		if resp.Active && resp.Text == "partial reply" &&
			len(resp.ToolUses) == 1 && resp.ToolUses[0].Output != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !resp.Active || resp.Status != "thinking" || resp.Thinking != "considering" {
		t.Fatalf("unexpected live snapshot: %+v", resp)
	}

	close(stub.release)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rr := httptest.NewRecorder()
		srv.handleGetThreadLive(rr, getThreadLiveRequest(th.ID, auth.Principal{Role: auth.RoleOwner}))
		var r2 struct {
			Active bool `json:"active"`
		}
		readJSONResponse(t, rr, &r2)
		if !r2.Active {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("live snapshot still active after turn completed")
}

func TestHandleListThreads_BusyFlag(t *testing.T) {
	srv, _, group, _ := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID

	stub := &liveThreadStub{release: make(chan struct{})}
	srv.threads.SetOneShotForTesting(stub.fn)

	th, err := srv.threads.Create(aliceID)
	if err != nil {
		t.Fatal(err)
	}

	list := func() map[string]map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/threads", nil)
		rr := httptest.NewRecorder()
		srv.handleListThreads(rr, authedRequest(req, auth.Principal{Role: auth.RoleOwner}))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Threads []map[string]any `json:"threads"`
		}
		readJSONResponse(t, rr, &resp)
		out := map[string]map[string]any{}
		for _, item := range resp.Threads {
			id, _ := item["id"].(string)
			out[id] = item
		}
		return out
	}

	before := list()
	if _, has := before[th.ID]["busy"]; has {
		t.Fatalf("idle thread should omit busy, got %+v", before[th.ID])
	}
	if before[th.ID]["agentId"] != aliceID {
		t.Fatalf("list item missing agentId: %+v", before[th.ID])
	}

	if _, err := srv.threads.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatal(err)
	}
	waitBusy := func(want bool) {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			got, _ := list()[th.ID]["busy"].(bool)
			if got == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("thread busy never became %v", want)
	}
	waitBusy(true)
	close(stub.release)
	waitBusy(false)
}

func TestHandleCreateThread_RemoteHeldAgent(t *testing.T) {
	srv, _, _, remote := newGroupDMHandlerTestServer(t)
	srv.agents.TeardownAgentRuntime(remote.ID)
	if _, ok := srv.agents.Get(remote.ID); ok {
		t.Fatal("agent still local after teardown")
	}
	now := time.Now().UnixMilli()
	if _, err := srv.agents.Store().AcquireAgentLock(context.Background(), remote.ID, "peer-remote", now, int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatalf("acquire lock: %v", err)
	}

	mk := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/threads", strings.NewReader(`{"agentId":"`+remote.ID+`"}`))
		rr := httptest.NewRecorder()
		srv.handleCreateThread(rr, authedRequest(req, auth.Principal{Role: auth.RoleOwner}))
		return rr
	}

	if rr := mk(); rr.Code != http.StatusBadRequest {
		t.Fatalf("no-router status = %d, body = %s", rr.Code, rr.Body.String())
	}

	srv.threads.SetOneShotRouter(func(ctx context.Context, agentID, userMessage string, opts agent.OneShotOpts) (<-chan agent.ChatEvent, error) {
		ch := make(chan agent.ChatEvent)
		close(ch)
		return ch, nil
	})
	rr := mk()
	if rr.Code != http.StatusCreated {
		t.Fatalf("remote thread status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var th agent.Thread
	readJSONResponse(t, rr, &th)
	if th.AgentID != remote.ID || th.AgentName != remote.Name {
		t.Fatalf("thread = %+v", th)
	}
}

func rewindThreadMessageRequest(threadID, msgID string, p auth.Principal) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+threadID+"/messages/"+msgID+"/rewind", nil)
	req.SetPathValue("id", threadID)
	req.SetPathValue("msgId", msgID)
	return authedRequest(req, p)
}

func TestHandleRewindThreadMessage(t *testing.T) {
	srv, _, group, outsider := newGroupDMHandlerTestServer(t)
	owner := auth.Principal{Role: auth.RoleOwner}
	srv.threads.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts agent.OneShotOpts) (<-chan agent.ChatEvent, error) {
		ch := make(chan agent.ChatEvent, 1)
		ch <- agent.ChatEvent{Type: "done", Message: &agent.Message{Content: "ok"}}
		close(ch)
		return ch, nil
	})
	th, err := srv.threads.Create(group.Members[0].AgentID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for srv.threads.ThreadBusy(th.ID) {
			if time.Now().After(deadline) {
				t.Fatal("thread never went idle")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	var ids []string
	for _, text := range []string{"one", "two", "three"} {
		m, err := srv.threads.PostUserMessage(ctx, th.ID, text, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
		waitIdle()
	}

	rr := httptest.NewRecorder()
	srv.handleRewindThreadMessage(rr, rewindThreadMessageRequest(th.ID, ids[1], auth.Principal{Role: auth.RoleAgent, AgentID: outsider.ID}))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("agent rewind status = %d, want 403, body = %s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	srv.handleRewindThreadMessage(rr, rewindThreadMessageRequest(th.ID, ids[1], owner))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp agent.ThreadRewindResult
	readJSONResponse(t, rr, &resp)
	if resp.MessagesRemoved != 4 {
		t.Fatalf("messagesRemoved = %d, want 4", resp.MessagesRemoved)
	}
	msgs, _, latest, err := srv.threads.Messages(th.ID, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].ID != ids[0] || msgs[1].Content != "ok" || latest != msgs[1].ID {
		t.Fatalf("after rewind: %d msgs, latest %q", len(msgs), latest)
	}

	rr = httptest.NewRecorder()
	srv.handleRewindThreadMessage(rr, rewindThreadMessageRequest(th.ID, ids[2], owner))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("removed-message status = %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	srv.handleRewindThreadMessage(rr, rewindThreadMessageRequest("th_missing", ids[0], owner))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing-thread status = %d", rr.Code)
	}
}
