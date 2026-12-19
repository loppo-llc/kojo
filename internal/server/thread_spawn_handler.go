package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

// Thread spawn: POST /api/v1/agents/{id}/thread-spawn. The agent, asked by a
// person, moves a piece of work into a new conversation on the surface it
// is talking on. See agent/thread_spawn.go.

const (
	threadSpawnBodyLimit = 64 << 10
	// threadSpawnSlackTimeout bounds the wait for the Slack package to open
	// the new thread: two Slack API calls and a local file write.
	threadSpawnSlackTimeout = 30 * time.Second
	// threadSpawnRateWindow / threadSpawnRateLimit cap how many threads one
	// agent may spawn in a window, so a confused agent cannot flood a
	// channel or the thread list.
	threadSpawnRateWindow = 10 * time.Minute
	threadSpawnRateLimit  = 5
)

type threadSpawnRequest struct {
	Title string `json:"title"`
	Brief string `json:"brief"`
}

type threadSpawnResponse struct {
	Status     string `json:"status"`
	Surface    string `json:"surface"`
	Title      string `json:"title"`
	SessionKey string `json:"sessionKey"`
	ThreadID   string `json:"threadId,omitempty"`
	Path       string `json:"path,omitempty"`
	URL        string `json:"url,omitempty"`
	Next       string `json:"next"`
}

// threadSpawnSlackResult is what the Slack package acknowledges a
// thread_spawn with.
type threadSpawnSlackResult struct {
	// SessionKey is package-relative, like every key on the wire.
	SessionKey string `json:"sessionKey"`
	URL        string `json:"url,omitempty"`
}

// threadSpawnLimiter remembers recent spawns per agent, and the spawned
// sessions whose registry entry could not be written.
type threadSpawnLimiter struct {
	mu     sync.Mutex
	recent map[string][]time.Time
	// unrecorded keeps the no-nesting rule for those sessions until restart.
	unrecorded map[string]bool
}

func (l *threadSpawnLimiter) markUnrecorded(sessionKey string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unrecorded == nil {
		l.unrecorded = map[string]bool{}
	}
	l.unrecorded[sessionKey] = true
}

func (l *threadSpawnLimiter) isUnrecorded(sessionKey string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unrecorded[sessionKey]
}

// take reserves a spawn for agentID and reports whether it is within the
// limit. The returned func gives the reservation back (the spawn failed).
func (l *threadSpawnLimiter) take(agentID string, now time.Time) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.recent == nil {
		l.recent = map[string][]time.Time{}
	}
	kept := l.recent[agentID][:0]
	for _, t := range l.recent[agentID] {
		if now.Sub(t) < threadSpawnRateWindow {
			kept = append(kept, t)
		}
	}
	if len(kept) >= threadSpawnRateLimit {
		l.recent[agentID] = kept
		return nil, false
	}
	l.recent[agentID] = append(kept, now)
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		list := l.recent[agentID]
		for i, t := range list {
			if t.Equal(now) {
				l.recent[agentID] = append(list[:i:i], list[i+1:]...)
				return
			}
		}
	}, true
}

func (s *Server) handleAgentThreadSpawn(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	if p := auth.FromContext(r.Context()); !p.IsAgent() || p.AgentID != agentID {
		writeError(w, http.StatusForbidden, "forbidden", "only the agent itself may use this route")
		return
	}
	if agent.AgentSealed(agentID) {
		writeError(w, http.StatusConflict, "agent_sealed", "agent is being archived or deleted")
		return
	}
	if _, ok := s.agents.Get(agentID); !ok {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, threadSpawnBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req threadSpawnRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body: "+err.Error())
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Brief = strings.TrimSpace(req.Brief)
	switch {
	case req.Title == "" || req.Brief == "":
		writeError(w, http.StatusBadRequest, "bad_request", "title and brief are required")
		return
	case strings.ContainsAny(req.Title, "\r\n") || utf8.RuneCountInString(req.Title) > agent.ThreadSpawnTitleLimit:
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("title must be one line of at most %d characters", agent.ThreadSpawnTitleLimit))
		return
	case utf8.RuneCountInString(req.Brief) > agent.ThreadSpawnBriefLimit:
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("brief must be at most %d characters", agent.ThreadSpawnBriefLimit))
		return
	}
	sourceKey := r.Header.Get(modelSwitchKeyHeader)
	if len(sourceKey) > modelSwitchKeyLimit {
		writeError(w, http.StatusBadRequest, "bad_request", "session key is too long")
		return
	}

	// The call must come from a turn that is running in the conversation it
	// names, the same check model switch makes: a key copied from elsewhere
	// cannot open threads in somebody else's conversation.
	if !threadSpawnCallerActive(s, agentID, sourceKey) {
		writeError(w, http.StatusConflict, "caller_not_active", agent.ErrThreadSpawnCallerInactive.Error())
		return
	}
	if agent.IsSpawnedThreadSession(agentID, sourceKey) || s.threadSpawns.isUnrecorded(sourceKey) {
		writeError(w, http.StatusConflict, "nested_spawn", agent.ErrThreadSpawnNested.Error()+"; do the work in this conversation instead")
		return
	}

	webuiThreadID, isWebUIThread := agent.ParseWebUIThreadSessionKey(sourceKey)
	slackSuffix, isSlack := extensionSessionSuffix(agentID, extensionSlackPackageID, sourceKey)
	if sourceKey != "" && !isWebUIThread && !isSlack {
		writeError(w, http.StatusBadRequest, "unsupported_surface", agent.ErrThreadSpawnUnsupported.Error()+" (supported: main chat, WebUI threads, Slack)")
		return
	}

	giveBack, ok := s.threadSpawns.take(agentID, time.Now())
	if !ok {
		writeError(w, http.StatusTooManyRequests, "rate_limited", agent.ErrThreadSpawnRateLimited.Error())
		return
	}
	var (
		res *threadSpawnResponse
		err error
	)
	if isSlack {
		res, err = s.spawnSlackThread(r.Context(), agentID, sourceKey, slackSuffix, req)
	} else {
		res, err = s.spawnWebUIThread(r.Context(), agentID, sourceKey, webuiThreadID, req)
	}
	if err != nil {
		var se *threadSpawnError
		if errors.As(err, &se) {
			// A thread that may exist keeps its slot, so retries after
			// unclear failures stay within the limit.
			if !se.mayExist {
				giveBack()
			}
			writeError(w, se.status, se.code, se.Error())
			return
		}
		giveBack()
		writeError(w, http.StatusInternalServerError, "spawn_failed", err.Error())
		return
	}
	s.logger.Info("thread spawned", "agent", agentID, "surface", res.Surface, "source", sourceKey, "session", res.SessionKey)
	writeJSONResponse(w, http.StatusCreated, res)
}

// threadSpawnCallerActive reports whether a turn is running in the named
// conversation: a user (or user-continued background) turn of the main chat
// for the empty key — not a cron or notification turn, which no person
// asked for — or an in-flight one-shot. A var so tests can stand in for a
// running turn.
var threadSpawnCallerActive = func(s *Server, agentID, sourceKey string) bool {
	if sourceKey == "" {
		return s.agents.IsBusyWithUserTurn(agentID)
	}
	_, ok := s.agents.InFlightOneShotOrigin(agentID, sourceKey)
	return ok
}

type threadSpawnError struct {
	status int
	code   string
	err    error
	// mayExist marks a failure after which the thread may have been
	// created anyway (the Slack extension did not give a clear answer).
	mayExist bool
}

func (e *threadSpawnError) Error() string { return e.err.Error() }
func (e *threadSpawnError) Unwrap() error { return e.err }

const threadSpawnNext = "The new conversation is already working on the brief. Tell the user where it went (url or path) in one or two lines and stop working on that task here."

func (s *Server) spawnWebUIThread(ctx context.Context, agentID, sourceKey, sourceThreadID string, req threadSpawnRequest) (*threadSpawnResponse, error) {
	if s.threads == nil {
		return nil, &threadSpawnError{http.StatusServiceUnavailable, "unavailable", errors.New("WebUI threads are not available"), false}
	}
	sourceLabel := "メインチャット"
	var (
		source []agent.ThreadSpawnSourceMessage
		err    error
	)
	if sourceThreadID != "" {
		var name string
		name, source, err = s.threads.ThreadSpawnSource(ctx, sourceThreadID, agentID)
		if err != nil {
			if errors.Is(err, agent.ErrThreadNotFound) {
				return nil, &threadSpawnError{http.StatusNotFound, "not_found", errors.New("source thread not found"), false}
			}
			return nil, fmt.Errorf("read source thread: %w", err)
		}
		sourceLabel = "スレッド「" + name + "」"
	} else {
		source, err = s.agents.MainChatSpawnSource(agentID)
		if err != nil {
			return nil, fmt.Errorf("read main chat: %w", err)
		}
	}

	th, err := s.threads.SpawnThread(ctx, agentID, req.Title, agent.ThreadSpawnMarker(sourceLabel, req.Brief), func(th *agent.Thread) (string, error) {
		// Named after the new thread and written before its turn starts, so
		// the prompt can point at it. The prompt promises it, so a thread
		// that cannot have it is not started.
		snapshot, err := agent.WriteThreadSpawnSourceSnapshot(agentID, "webui-"+th.ID, sourceLabel, source)
		if err != nil {
			return "", fmt.Errorf("save source history: %w", err)
		}
		if err := agent.RecordSpawnedThreadSession(agentID, th.SessionKey, sourceKey); err != nil {
			return "", fmt.Errorf("record spawned thread: %w", err)
		}
		return agent.BuildThreadSpawnPrompt(agent.ThreadSpawnPrompt{
			SourceLabel: sourceLabel, Title: req.Title, Brief: req.Brief, SourceHistory: snapshot,
		}), nil
	})
	if err != nil {
		if errors.Is(err, agent.ErrAgentArchived) {
			return nil, &threadSpawnError{http.StatusConflict, "agent_archived", err, false}
		}
		return nil, err
	}
	// Only a path: kojo does not know the address the user's browser reaches
	// the WebUI at. The thread also shows up in the WebUI's thread list.
	return &threadSpawnResponse{
		Status: "spawned", Surface: "webui", Title: th.Name, SessionKey: th.SessionKey,
		ThreadID: th.ID, Path: "/threads/" + th.ID, Next: threadSpawnNext,
	}, nil
}

func (s *Server) spawnSlackThread(ctx context.Context, agentID, sourceKey, sourceSuffix string, req threadSpawnRequest) (*threadSpawnResponse, error) {
	st := s.extensionEvents.get(extensionEventKey{extensionID: extensionSlackPackageID, agentID: agentID})
	if st == nil {
		return nil, &threadSpawnError{http.StatusServiceUnavailable, "slack_unavailable", errors.New("the Slack extension is not connected for this agent"), false}
	}
	// No history snapshot here: kojo-ext-slack appends an "## The original
	// conversation" section (channel, thread_ts, permalink, its local history
	// file), which is what "given below" in the prompt refers to.
	prompt := agent.BuildThreadSpawnPrompt(agent.ThreadSpawnPrompt{
		SourceLabel: "a Slack thread", Title: req.Title, Brief: req.Brief,
	})
	raw, err := st.requestResult(ctx, extensionChatEvent{
		Type: "thread_spawn", SessionKey: sourceSuffix, Title: req.Title, Prompt: prompt,
	}, threadSpawnSlackTimeout)
	if err != nil {
		if errors.Is(err, errExtensionEventAckTimeout) {
			err = fmt.Errorf("%w; kojo-ext-slack may be too old to support thread spawn — update it", err)
		}
		// Only an explicit refusal from the package says nothing was posted.
		var refused *extensionEventRefusal
		return nil, &threadSpawnError{http.StatusBadGateway, "slack_spawn_failed", err, !errors.As(err, &refused)}
	}
	var result threadSpawnSlackResult
	if len(raw) == 0 || json.Unmarshal(raw, &result) != nil || !extensionSessionKeyRe.MatchString(result.SessionKey) {
		// The package created something but did not say what: kojo cannot
		// mark it as spawned, so say so rather than report success.
		return nil, &threadSpawnError{http.StatusBadGateway, "slack_spawn_failed", errors.New("the Slack extension answered without the new thread's session key"), true}
	}
	newKey := extensionSessionKey(agentID, extensionSlackPackageID, result.SessionKey)
	if err := agent.RecordSpawnedThreadSession(agentID, newKey, sourceKey); err != nil {
		// The thread is already running, so this is still a success; the
		// session at least cannot spawn again until kojo restarts.
		s.threadSpawns.markUnrecorded(newKey)
		s.logger.Warn("thread spawn: failed to record spawned Slack session", "agent", agentID, "session", newKey, "err", err)
	}
	return &threadSpawnResponse{
		Status: "spawned", Surface: "slack", Title: req.Title, SessionKey: newKey, URL: result.URL, Next: threadSpawnNext,
	}, nil
}
