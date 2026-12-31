package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/store"
)

func (s *Server) requireThreadOwner(w http.ResponseWriter, r *http.Request) bool {
	p := auth.FromContext(r.Context())
	if p.HasOwnerAuthority() {
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden", "owner access required")
	return false
}

func (s *Server) threadIfMatchPrecheck(w http.ResponseWriter, r *http.Request, threadID, ifMatch string, ifMatchPresent bool) bool {
	ctx := r.Context()
	if !ifMatchPresent {
		return s.enforceIfMatchPresence(w, r, ifMatchPresent)
	}
	st := s.agents.Store()
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "If-Match unsupported on this server")
		return false
	}
	dbCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rec, err := st.GetThread(dbCtx, threadID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "thread not found")
			return false
		}
		s.logger.Error("thread If-Match precheck: read failed", "id", threadID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return false
	}
	if ifMatch != "*" && rec.ETag != ifMatch {
		writeError(w, http.StatusPreconditionFailed, "precondition_failed", "If-Match: etag mismatch")
		return false
	}
	return true
}

func (s *Server) echoThreadETag(w http.ResponseWriter, r *http.Request, id string) {
	st := s.agents.Store()
	if st == nil {
		return
	}
	dbCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if rec, err := st.GetThread(dbCtx, id); err == nil {
		w.Header().Set("ETag", quoteETag(rec.ETag))
	}
}

type threadListItem struct {
	*agent.Thread
	Busy bool `json:"busy,omitempty"`
}

func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	agentFilter := r.URL.Query().Get("agentId")
	var threads []*agent.Thread
	if agentFilter != "" {
		threads = s.threads.ListForAgent(agentFilter)
	} else {
		threads = s.threads.List()
	}
	if threads == nil {
		threads = []*agent.Thread{}
	}
	items := make([]threadListItem, len(threads))
	for i, th := range threads {
		items[i] = threadListItem{Thread: th, Busy: s.threads.ThreadBusy(th.ID)}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{"threads": items})
}

func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	var req struct {
		AgentID string `json:"agentId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	if req.AgentID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "agentId is required")
		return
	}
	th, err := s.threads.Create(req.AgentID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusCreated, th)
}

type threadDetailResponse struct {
	*agent.Thread
	AgentStatus string `json:"agentStatus,omitempty"`
	Busy        bool   `json:"busy,omitempty"`
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	th, ok := s.threads.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "thread not found: "+id)
		return
	}
	status := "unknown"
	if avail, found := s.agents.IsAgentDMAvailable(th.AgentID); found {
		if avail && s.agents.IsBusyForStatus(th.AgentID) {
			status = "busy"
		} else if avail {
			status = "online"
		} else {
			status = "offline"
		}
	}
	writeJSONResponse(w, http.StatusOK, threadDetailResponse{
		Thread:      th,
		AgentStatus: status,
		Busy:        s.threads.ThreadBusy(th.ID),
	})
}

func (s *Server) handleRenameThread(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	ifMatch, ifMatchPresent, err := extractDomainIfMatch(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid If-Match header")
		return
	}
	if !s.enforceIfMatchPresence(w, r, ifMatchPresent) {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "name is required")
		return
	}
	releasePatch := s.threads.LockPatch(id)
	defer releasePatch()

	etagMatch := ifMatch
	if etagMatch == "*" {
		etagMatch = ""
	}
	th, etag, err := s.threads.Rename(r.Context(), id, req.Name, etagMatch)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrETagMismatch):
			writeError(w, http.StatusPreconditionFailed, "precondition_failed", "If-Match does not match current ETag")
		case errors.Is(err, agent.ErrThreadNotFound), errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		default:
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		}
		return
	}
	if etag != "" {
		w.Header().Set("ETag", quoteETag(etag))
	} else {
		s.echoThreadETag(w, r, id)
	}
	writeJSONResponse(w, http.StatusOK, th)
}

func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	ifMatch, ifMatchPresent, ok := s.parseIfMatchStrict(w, r,
		"If-Match: * is not supported on DELETE /threads/{id}; send a specific etag or omit the header")
	if !ok {
		return
	}
	releasePatch := s.threads.LockPatch(id)
	defer releasePatch()

	if !s.threadIfMatchPrecheck(w, r, id, ifMatch, ifMatchPresent) {
		return
	}
	if err := s.threads.Delete(id); err != nil {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleGetThreadMessages(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			limit = n
		}
	}
	before := r.URL.Query().Get("before")
	msgs, hasMore, latestID, err := s.threads.Messages(id, limit, before)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if msgs == nil {
		msgs = []*agent.ThreadMessage{}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"messages":        msgs,
		"hasMore":         hasMore,
		"latestMessageId": latestID,
	})
}

func (s *Server) handleClearThreadMessages(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	deleted, err := s.threads.ClearMessages(r.Context(), id)
	if err != nil {
		if errors.Is(err, agent.ErrThreadNotFound) || errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		s.logger.Error("clear thread messages failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"ok":      true,
		"deleted": deleted,
	})
}

func (s *Server) handlePostThreadMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	var req struct {
		Content            string                    `json:"content"`
		Attachments        []agent.MessageAttachment `json:"attachments,omitempty"`
		AllowDuringRestart bool                      `json:"allowDuringRestart,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	cleanAtts := validateAttachments(req.Attachments)
	if req.Content == "" && len(cleanAtts) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "content or attachments required")
		return
	}
	postCtx := restartSendCtx(r.Context(), r, req.AllowDuringRestart)
	msg, err := s.threads.PostUserMessage(postCtx, id, req.Content, cleanAtts)
	if err != nil {
		if errors.Is(err, agent.ErrThreadNotFound) {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		if errors.Is(err, agent.ErrQuiescing) {
			s.writeQuiesceError(w, err)
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, msg)
}

func (s *Server) handleSteerThread(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	var req struct {
		Content            string `json:"content"`
		AllowDuringRestart bool   `json:"allowDuringRestart,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "content is required")
		return
	}
	steerCtx := restartSendCtx(r.Context(), r, req.AllowDuringRestart)
	msg, err := s.threads.Steer(steerCtx, id, req.Content)
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrQuiescing):
			s.writeQuiesceError(w, err)
		case errors.Is(err, agent.ErrThreadNotFound):
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, agent.ErrAgentNotBusy):
			writeError(w, http.StatusConflict, "not_busy", "no thread turn in progress")
		case errors.Is(err, agent.ErrSteerUnsupported):
			writeError(w, http.StatusConflict, "unsupported", err.Error())
		case errors.Is(err, agent.ErrSteerDeliveryUncertain):
			writeError(w, http.StatusBadGateway, "delivery_uncertain", "the steer may have reached the remote holder; the message was retained")
		default:
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		}
		return
	}
	writeJSONResponse(w, http.StatusOK, msg)
}

func (s *Server) handleStopThreadTurn(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.threads.Get(id); !ok {
		writeError(w, http.StatusNotFound, "not_found", "thread not found: "+id)
		return
	}
	if !s.threads.StopTurn(id) {
		writeError(w, http.StatusConflict, "not_busy", "no thread turn in progress")
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{"stopped": true})
}

func (s *Server) handleRewindThreadMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	res, err := s.threads.Rewind(id, r.PathValue("msgId"))
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrThreadNotFound), errors.Is(err, agent.ErrMessageNotFound):
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, agent.ErrAgentBusy):
			writeError(w, http.StatusConflict, "busy", "thread is busy; stop the current turn first")
		case errors.Is(err, agent.ErrThreadGoalBound):
			writeError(w, http.StatusConflict, "goal_bound", "clear the Codex goal before rewinding this thread")
		default:
			s.logger.Error("rewind thread failed", "id", id, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		}
		return
	}
	writeJSONResponse(w, http.StatusOK, res)
}

func (s *Server) handleGetThreadLive(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.threads.Get(id); !ok {
		writeError(w, http.StatusNotFound, "not_found", "thread not found: "+id)
		return
	}
	active, snap := s.threads.ThreadLive(id)
	if !active {
		writeJSONResponse(w, http.StatusOK, map[string]any{"active": false})
		return
	}
	writeJSONResponse(w, http.StatusOK, struct {
		Active bool `json:"active"`
		agent.ThreadLiveSnapshot
	}{Active: true, ThreadLiveSnapshot: snap})
}

func (s *Server) handleGetThreadUnread(w http.ResponseWriter, r *http.Request) {
	if !s.requireThreadOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	after := r.URL.Query().Get("after")
	count, hasMore, err := s.threads.UnreadInfo(id, after, 0)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"count":   count,
		"hasMore": hasMore,
	})
}

func (s *Server) handleMarkThreadRead(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if p := auth.FromContext(r.Context()); !p.IsOwner() {
		writeError(w, http.StatusForbidden, "forbidden", "owner access required")
		return
	}
	var body struct {
		MessageID string `json:"messageId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if err := s.threads.MarkRead(id, body.MessageID); err != nil {
		if errors.Is(err, agent.ErrThreadNotFound) {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		s.logger.Error("mark thread read failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{"ok": true})
}
