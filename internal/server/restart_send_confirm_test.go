package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/auth"
)

func decodeErrCode(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode error JSON %q: %v", string(body), err)
	}
	return payload.Error.Code
}

func TestRestartSendConfirm_ThreadAndGroupDMAndSteer(t *testing.T) {
	srv, _, group, outsider := newGroupDMHandlerTestServer(t)
	th, err := srv.threads.Create(group.Members[0].AgentID)
	if err != nil {
		t.Fatal(err)
	}

	srv.agents.SetQuiescing(true)
	defer srv.agents.SetQuiescing(false)

	// 1. Thread post without allowDuringRestart -> 409 server_restarting and no message saved.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+th.ID+"/messages",
		bytes.NewBufferString(`{"content":"hello while restarting"}`))
	req.SetPathValue("id", th.ID)
	req = authedRequest(req, auth.Principal{Role: auth.RoleOwner})
	rr := httptest.NewRecorder()
	srv.handlePostThreadMessage(rr, req)
	if rr.Code != http.StatusConflict || decodeErrCode(t, rr.Body.Bytes()) != "server_restarting" {
		t.Fatalf("thread post without confirm = %d %s, want 409 server_restarting", rr.Code, rr.Body.String())
	}
	msgs, _, _, err := srv.threads.Messages(th.ID, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("unconfirmed thread post persisted %d messages, want 0", len(msgs))
	}

	// 2. Thread post with allowDuringRestart (Owner) -> 200 and message persisted.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+th.ID+"/messages",
		bytes.NewBufferString(`{"content":"confirmed thread post","allowDuringRestart":true}`))
	req2.SetPathValue("id", th.ID)
	req2 = authedRequest(req2, auth.Principal{Role: auth.RoleOwner})
	rr2 := httptest.NewRecorder()
	srv.handlePostThreadMessage(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("confirmed thread post = %d %s, want 200", rr2.Code, rr2.Body.String())
	}

	// 3. Thread steer without confirm -> 409 server_restarting.
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+th.ID+"/steer",
		bytes.NewBufferString(`{"content":"steer while restarting"}`))
	req3.SetPathValue("id", th.ID)
	req3 = authedRequest(req3, auth.Principal{Role: auth.RoleOwner})
	rr3 := httptest.NewRecorder()
	srv.handleSteerThread(rr3, req3)
	if rr3.Code != http.StatusConflict || decodeErrCode(t, rr3.Body.Bytes()) != "server_restarting" {
		t.Fatalf("thread steer without confirm = %d %s, want 409 server_restarting", rr3.Code, rr3.Body.String())
	}

	// 4. Group DM user post without confirm -> 409 server_restarting and no message saved.
	req4 := httptest.NewRequest(http.MethodPost, "/api/v1/groupdms/"+group.ID+"/user-messages",
		bytes.NewBufferString(`{"content":"group post while restarting"}`))
	req4.SetPathValue("id", group.ID)
	req4 = authedRequest(req4, auth.Principal{Role: auth.RoleOwner})
	rr4 := httptest.NewRecorder()
	srv.handlePostGroupUserMessage(rr4, req4)
	if rr4.Code != http.StatusConflict || decodeErrCode(t, rr4.Body.Bytes()) != "server_restarting" {
		t.Fatalf("group user post without confirm = %d %s, want 409 server_restarting", rr4.Code, rr4.Body.String())
	}
	gmsgs, _, _, err := srv.groupdms.Messages(group.ID, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(gmsgs) != 0 {
		t.Fatalf("unconfirmed group post persisted %d messages, want 0", len(gmsgs))
	}

	// 5. Group DM user post with allowDuringRestart (Owner) -> 200.
	req5 := httptest.NewRequest(http.MethodPost, "/api/v1/groupdms/"+group.ID+"/user-messages",
		bytes.NewBufferString(`{"content":"confirmed group post","allowDuringRestart":true}`))
	req5.SetPathValue("id", group.ID)
	req5 = authedRequest(req5, auth.Principal{Role: auth.RoleOwner})
	rr5 := httptest.NewRecorder()
	srv.handlePostGroupUserMessage(rr5, req5)
	if rr5.Code != http.StatusOK {
		t.Fatalf("confirmed group user post = %d %s, want 200", rr5.Code, rr5.Body.String())
	}

	// 6. Agent steer without confirm -> 409 server_restarting; with confirm -> passes quiesce gate (reaches not_busy).
	req6 := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+outsider.ID+"/steer",
		bytes.NewBufferString(`{"content":"steer"}`))
	req6.SetPathValue("id", outsider.ID)
	req6 = authedRequest(req6, auth.Principal{Role: auth.RoleOwner})
	rr6 := httptest.NewRecorder()
	srv.handleSteerAgent(rr6, req6)
	if rr6.Code != http.StatusConflict || decodeErrCode(t, rr6.Body.Bytes()) != "server_restarting" {
		t.Fatalf("agent steer without confirm = %d %s, want 409 server_restarting", rr6.Code, rr6.Body.String())
	}

	req7 := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+outsider.ID+"/steer",
		bytes.NewBufferString(`{"content":"steer","allowDuringRestart":true}`))
	req7.SetPathValue("id", outsider.ID)
	req7 = authedRequest(req7, auth.Principal{Role: auth.RoleOwner})
	rr7 := httptest.NewRecorder()
	srv.handleSteerAgent(rr7, req7)
	if rr7.Code != http.StatusConflict || decodeErrCode(t, rr7.Body.Bytes()) != "not_busy" {
		t.Fatalf("confirmed agent steer = %d %s, want 409 not_busy (past quiesce gate)", rr7.Code, rr7.Body.String())
	}

	// 7. Non-Owner caller cannot bypass the restart gate even with allowDuringRestart=true.
	req8 := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+outsider.ID+"/steer",
		bytes.NewBufferString(`{"content":"steer","allowDuringRestart":true}`))
	req8.SetPathValue("id", outsider.ID)
	req8 = authedRequest(req8, auth.Principal{Role: auth.RoleAgent, AgentID: outsider.ID})
	rr8 := httptest.NewRecorder()
	srv.handleSteerAgent(rr8, req8)
	if rr8.Code != http.StatusConflict || decodeErrCode(t, rr8.Body.Bytes()) != "server_restarting" {
		t.Fatalf("non-owner allowDuringRestart = %d %s, want 409 server_restarting", rr8.Code, rr8.Body.String())
	}

	// 8. Once WaitAllChatsIdle finishes and seals shutdownLocked, errors fall back
	// to plain "busy" (not confirmable) and allowDuringRestart is refused.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.agents.WaitAllChatsIdle(ctx); err != nil {
		t.Fatalf("WaitAllChatsIdle: %v", err)
	}
	req9 := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+outsider.ID+"/steer",
		bytes.NewBufferString(`{"content":"steer","allowDuringRestart":true}`))
	req9.SetPathValue("id", outsider.ID)
	req9 = authedRequest(req9, auth.Principal{Role: auth.RoleOwner})
	rr9 := httptest.NewRecorder()
	srv.handleSteerAgent(rr9, req9)
	if rr9.Code != http.StatusConflict || decodeErrCode(t, rr9.Body.Bytes()) != "busy" {
		t.Fatalf("post-seal confirmed steer = %d %s, want 409 busy", rr9.Code, rr9.Body.String())
	}
}
