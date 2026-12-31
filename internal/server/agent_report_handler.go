package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

const (
	agentReportBodyLimit    = 64 << 10
	agentReportContentLimit = 32000
	agentReportTitleLimit   = 80
)

type agentReportRequest struct {
	Content  string `json:"content"`
	Target   string `json:"target,omitempty"`   // "main" (default) | "thread"
	ThreadID string `json:"threadId,omitempty"` // optional existing thread when target=="thread"
	Title    string `json:"title,omitempty"`    // optional title when creating a new thread
}

type agentReportResponse struct {
	Target     string `json:"target"`
	MessageID  string `json:"messageId"`
	Timestamp  string `json:"timestamp"`
	ThreadID   string `json:"threadId,omitempty"`
	ThreadName string `json:"threadName,omitempty"`
}

// handleAgentReport handles POST /api/v1/agents/{id}/report.
//
// Append-only completion report API for agents running in isolated sessions
// (such as Group DM per-room turns). Appends an assistant message directly to
// the agent's main chat or a WebUI thread without acquiring the main chat busy
// slot or launching an additional LLM turn.
func (s *Server) handleAgentReport(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "agents unavailable")
		return
	}
	agentID := r.PathValue("id")
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "missing agent id")
		return
	}
	p := auth.FromContext(r.Context())
	if !p.IsOwner() && !p.IsPeer() && !(p.IsAgent() && p.AgentID == agentID) {
		writeError(w, http.StatusForbidden, "forbidden", "agents may only post reports for themselves")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, agentReportBodyLimit)
	var req agentReportRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body: "+err.Error())
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "unexpected trailing data in request body")
		return
	}

	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "content is required")
		return
	}
	if utf8.RuneCountInString(content) > agentReportContentLimit {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("content must be at most %d characters", agentReportContentLimit))
		return
	}

	target := strings.TrimSpace(req.Target)
	if target == "" {
		target = "main"
	}
	if target != "main" && target != "thread" {
		writeError(w, http.StatusBadRequest, "bad_request", `target must be "main" or "thread"`)
		return
	}
	threadID := strings.TrimSpace(req.ThreadID)
	title := strings.TrimSpace(req.Title)

	if target == "main" {
		if threadID != "" || title != "" {
			writeError(w, http.StatusBadRequest, "bad_request", `threadId and title are only valid when target is "thread"`)
			return
		}
		msg, err := s.agents.AppendAssistantMessage(agentID, content)
		if err != nil {
			switch {
			case errors.Is(err, agent.ErrAgentNotFound):
				writeError(w, http.StatusNotFound, "not_found", err.Error())
			case errors.Is(err, agent.ErrAgentArchived):
				writeError(w, http.StatusConflict, "agent_archived", err.Error())
			default:
				s.logger.Error("agent report to main failed", "agent", agentID, "err", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "failed to save report")
			}
			return
		}
		writeJSONResponse(w, http.StatusCreated, agentReportResponse{
			Target:    "main",
			MessageID: msg.ID,
			Timestamp: msg.Timestamp,
		})
		return
	}

	// target == "thread"
	if s.threads == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "threads are not available on this host")
		return
	}
	if title != "" && (strings.ContainsAny(title, "\r\n") || utf8.RuneCountInString(title) > agentReportTitleLimit) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("title must be one line of at most %d characters", agentReportTitleLimit))
		return
	}
	if threadID != "" && title != "" {
		writeError(w, http.StatusBadRequest, "bad_request", "specify either threadId or title, not both")
		return
	}

	if threadID != "" {
		msg, err := s.threads.AppendAssistantReport(threadID, agentID, content)
		if err != nil {
			switch {
			case errors.Is(err, agent.ErrAgentNotFound), errors.Is(err, agent.ErrThreadNotFound):
				writeError(w, http.StatusNotFound, "not_found", err.Error())
			case errors.Is(err, agent.ErrThreadNotOwned):
				writeError(w, http.StatusForbidden, "forbidden", err.Error())
			case errors.Is(err, agent.ErrAgentArchived):
				writeError(w, http.StatusConflict, "agent_archived", err.Error())
			default:
				s.logger.Error("agent report to thread failed", "agent", agentID, "thread", threadID, "err", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "failed to save report")
			}
			return
		}
		var threadName string
		if th, ok := s.threads.Get(threadID); ok && th != nil {
			threadName = th.Name
		}
		writeJSONResponse(w, http.StatusCreated, agentReportResponse{
			Target:     "thread",
			ThreadID:   threadID,
			ThreadName: threadName,
			MessageID:  msg.ID,
			Timestamp:  msg.Timestamp,
		})
		return
	}

	th, msg, err := s.threads.CreateReportThread(r.Context(), agentID, title, content)
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrAgentNotFound):
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, agent.ErrAgentArchived):
			writeError(w, http.StatusConflict, "agent_archived", err.Error())
		default:
			s.logger.Error("agent report thread creation failed", "agent", agentID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to create report thread")
		}
		return
	}
	writeJSONResponse(w, http.StatusCreated, agentReportResponse{
		Target:     "thread",
		ThreadID:   th.ID,
		ThreadName: th.Name,
		MessageID:  msg.ID,
		Timestamp:  msg.Timestamp,
	})
}
