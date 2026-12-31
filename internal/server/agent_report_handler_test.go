package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

func postAgentReport(srv *Server, agentID, body string, p auth.Principal) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/report", strings.NewReader(body))
	req.SetPathValue("id", agentID)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.handleAgentReport(rr, authedRequest(req, p))
	return rr
}

func TestHandleAgentReport_MainChatNonBlockingAndNotifies(t *testing.T) {
	srv, _, group, outsider := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID

	directCh, unwatch := srv.agents.WatchDirectMessages(aliceID)
	defer unwatch()

	pushCh := make(chan string, 1)
	srv.agents.OnChatDone = func(ag *agent.Agent, msg *agent.Message) {
		pushCh <- ag.ID + ":" + msg.Content
	}

	// Self-report to main chat (default target).
	rr := postAgentReport(srv, aliceID, `{"content":"Group DM summary: done"}`, auth.Principal{
		Role:    auth.RoleAgent,
		AgentID: aliceID,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp agentReportResponse
	readJSONResponse(t, rr, &resp)
	if resp.Target != "main" || resp.MessageID == "" || resp.Timestamp == "" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Persisted in main transcript as assistant message without triggering any turn.
	msgs, err := srv.agents.Messages(aliceID, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != resp.MessageID || msgs[0].Role != "assistant" || msgs[0].Content != "Group DM summary: done" {
		t.Fatalf("transcript = %+v", msgs)
	}

	// Delivered live to WatchDirectMessages subscribers.
	select {
	case dm := <-directCh:
		if dm.ID != resp.MessageID || dm.Content != "Group DM summary: done" {
			t.Fatalf("direct message = %+v", dm)
		}
	case <-time.After(time.Second):
		t.Fatal("direct message watcher did not receive report")
	}

	// Fired OnChatDone web-push callback.
	select {
	case got := <-pushCh:
		if got != aliceID+":Group DM summary: done" {
			t.Fatalf("OnChatDone = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("OnChatDone not fired for main report")
	}

	// Another agent cannot post a report on Alice's behalf.
	rrForbidden := postAgentReport(srv, aliceID, `{"content":"spoof"}`, auth.Principal{
		Role:    auth.RoleAgent,
		AgentID: outsider.ID,
	})
	if rrForbidden.Code != http.StatusForbidden {
		t.Fatalf("other agent status = %d, want 403", rrForbidden.Code)
	}
}

func TestHandleAgentReport_ThreadCreateAndAppend(t *testing.T) {
	srv, _, group, outsider := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID
	aliceP := auth.Principal{Role: auth.RoleAgent, AgentID: aliceID}

	replyPush := make(chan string, 2)
	srv.threads.OnThreadReply = func(agentID, threadID string, msg *agent.ThreadMessage) {
		replyPush <- agentID + ":" + threadID + ":" + msg.Content
	}

	// Create a new thread with explicit title.
	rr := postAgentReport(srv, aliceID, `{"target":"thread","title":"API review","content":"All checks passed."}`, aliceP)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create thread report status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var created agentReportResponse
	readJSONResponse(t, rr, &created)
	if created.Target != "thread" || created.ThreadID == "" || created.ThreadName != "API review" || created.MessageID == "" {
		t.Fatalf("created = %+v", created)
	}

	// Append a second report into the same thread.
	rr2 := postAgentReport(srv, aliceID, `{"target":"thread","threadId":"`+created.ThreadID+`","content":"Follow-up detail."}`, aliceP)
	if rr2.Code != http.StatusCreated {
		t.Fatalf("append thread report status = %d, body = %s", rr2.Code, rr2.Body.String())
	}
	var appended agentReportResponse
	readJSONResponse(t, rr2, &appended)
	if appended.ThreadID != created.ThreadID || appended.MessageID == created.MessageID {
		t.Fatalf("appended = %+v", appended)
	}

	msgs, _, _, err := srv.threads.Messages(created.ThreadID, 10, "")
	if err != nil {
		t.Fatalf("thread Messages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Content != "All checks passed." || msgs[1].Content != "Follow-up detail." {
		t.Fatalf("thread msgs = %+v", msgs)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-replyPush:
		case <-time.After(time.Second):
			t.Fatalf("missing OnThreadReply notification #%d", i+1)
		}
	}

	// Outsider cannot append a report into Alice's thread (even using Outsider's own /report route).
	rrCross := postAgentReport(srv, outsider.ID, `{"target":"thread","threadId":"`+created.ThreadID+`","content":"hijack"}`, auth.Principal{
		Role:    auth.RoleAgent,
		AgentID: outsider.ID,
	})
	if rrCross.Code != http.StatusForbidden {
		t.Fatalf("cross-agent thread report status = %d, want 403", rrCross.Code)
	}

	// Creating a thread report without title derives a sensible title from content.
	rrAuto := postAgentReport(srv, aliceID, `{"target":"thread","content":"# Release summary\nDetails here"}`, aliceP)
	if rrAuto.Code != http.StatusCreated {
		t.Fatalf("auto-title status = %d, body = %s", rrAuto.Code, rrAuto.Body.String())
	}
	var autoResp agentReportResponse
	readJSONResponse(t, rrAuto, &autoResp)
	if autoResp.ThreadName != "Release summary" {
		t.Fatalf("derived ThreadName = %q, want %q", autoResp.ThreadName, "Release summary")
	}

	// Main chat remained completely untouched by thread reports.
	mainMsgs, err := srv.agents.Messages(aliceID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(mainMsgs) != 0 {
		t.Fatalf("main chat polluted by thread reports: %+v", mainMsgs)
	}
}

func TestHandleAgentReport_Validation(t *testing.T) {
	srv, _, group, _ := newGroupDMHandlerTestServer(t)
	aliceID := group.Members[0].AgentID
	aliceP := auth.Principal{Role: auth.RoleAgent, AgentID: aliceID}

	cases := []struct {
		name string
		body string
	}{
		{"empty content", `{"content":"   "}`},
		{"invalid target", `{"content":"ok","target":"slack"}`},
		{"threadId with main", `{"content":"ok","target":"main","threadId":"th_1"}`},
		{"title with main", `{"content":"ok","target":"main","title":"hi"}`},
		{"both threadId and title", `{"content":"ok","target":"thread","threadId":"th_1","title":"hi"}`},
		{"multiline title", `{"content":"ok","target":"thread","title":"line1\nline2"}`},
		{"unknown field", `{"content":"ok","extra":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := postAgentReport(srv, aliceID, tc.body, aliceP)
			if rr.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400 (body=%s)", tc.name, rr.Code, rr.Body.String())
			}
		})
	}
}
