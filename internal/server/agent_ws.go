package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/uploadpath"
)

// agentHeartbeatInterval is the cadence of the application-level
// heartbeat frame. The client watchdog (useAgentWebSocket.ts) declares
// the socket dead after ~45s of silence, so 20s keeps two heartbeats
// (plus slack) inside that window even if one frame is lost. var (not
// const) only so tests can shrink it.
var agentHeartbeatInterval = 20 * time.Second

// agentHeartbeatMsg is the application-level liveness frame. Unlike the
// protocol-level Ping (which a TLS-terminating proxy such as
// `tailscale serve` can absorb without the browser ever observing it),
// this JSON event flows end-to-end to the browser, giving the client a
// positive signal it can time out on. Unknown to old clients, whose
// event switch has no default case and ignores it.
func agentHeartbeatMsg() map[string]any {
	return map[string]any{"type": "ping", "t": time.Now().UnixMilli()}
}

// agentConnectedMsg is the handshake frame sent once at the top of every
// agent WS connection. It carries the running server version so the
// client can detect a stale frontend after a deploy: the WS reconnects
// on every server restart, so a version that no longer matches the
// loaded bundle means a new build is live (see web lib/versionCheck.ts).
// Unknown to old clients, whose event switch has no default case and
// ignores it.
func agentConnectedMsg(version string) map[string]any {
	return map[string]any{"type": "connected", "version": version}
}

// Agent WebSocket message types
type agentWSClientMsg struct {
	Type               string                    `json:"type"`                         // "message", "abort", "steer"
	Content            string                    `json:"content"`                      // for "message"/"steer" types
	Attachments        []agent.MessageAttachment `json:"attachments,omitempty"`        // file attachments
	AllowDuringRestart bool                      `json:"allowDuringRestart,omitempty"` // operator confirmed sending during restart drain
}

func (s *Server) handleAgentWebSocket(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "missing agent id")
		return
	}

	if _, ok := s.agents.Get(agentID); !ok {
		writeError(w, http.StatusNotFound, "not_found", "agent not found: "+agentID)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: wsOriginPatterns,
	})
	if err != nil {
		s.logger.Error("agent websocket accept failed", "err", err)
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(256 * 1024) // 256KB max for chat messages

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	s.logger.Debug("agent websocket connected", "agent", agentID)

	// Handshake: announce the running server version as the very first
	// frame — before any resume replay, chat, or heartbeat — so the client
	// can prompt a reload when a deploy has made its loaded bundle stale.
	// A write failure just means the client vanished; the loop below
	// notices via ctx.
	_ = writeJSON(ctx, conn, agentConnectedMsg(s.version))

	bgEvents, bgUnsub := s.resumeBackgroundChat(ctx, conn, agentID)
	defer func() {
		if bgUnsub != nil {
			bgUnsub()
		}
	}()

	// Watch for new chats started by cron/notify while this WS is idle.
	// (Slack-driven chats use ChatOneShot and intentionally do not trigger
	// this signal — they have their own platform transcript.)
	chatStarted, unwatchChat := s.agents.WatchChatStart(agentID)
	defer unwatchChat()

	directMsgs, unwatchDirect := s.agents.WatchDirectMessages(agentID)
	defer unwatchDirect()

	// Channel for client messages (read goroutine → main loop)
	clientMsgs := make(chan agentWSClientMsg, 8)

	// Application-level heartbeat. Emitted only from the main loop and
	// streamAgentEvents — both run on THIS goroutine — so it serializes
	// with every other writeJSON. coder/websocket forbids concurrent
	// data writes, which is also why this is a ticker consumed in the
	// select rather than its own goroutine (unlike the protocol Ping
	// above, whose control frame IS safe to write concurrently).
	heartbeat := time.NewTicker(agentHeartbeatInterval)
	defer heartbeat.Stop()

	// Keepalive ping
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
				if err := conn.Ping(pingCtx); err != nil {
					// Symmetric to the read goroutine's classification:
					// suppress the log when we initiated the close
					// (ctx cancelled) and when the peer closed
					// cleanly. The interesting case for diagnosing
					// reconnect storms is everything else (ping
					// timeout, peer-side reset). Info there;
					// browser-reload churn at Debug.
					if ctx.Err() == nil {
						switch websocket.CloseStatus(err) {
						case websocket.StatusNormalClosure, websocket.StatusGoingAway, websocket.StatusNoStatusRcvd:
							s.logger.Debug("agent websocket ping closed by client",
								"agent", agentID, "err", err)
						default:
							if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
								s.logger.Debug("agent websocket ping closed (EOF)",
									"agent", agentID, "err", err)
							} else {
								s.logger.Info("agent websocket ping failed, closing",
									"agent", agentID, "err", err)
							}
						}
					}
					pingCancel()
					cancel()
					return
				}
				pingCancel()
			}
		}
	}()

	// Read goroutine: continuously reads from client, decoupled from write
	go func() {
		defer cancel()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				// Classify the close reason so reconnect storms
				// (the case this log is here to diagnose) stand
				// out against normal browser-reload churn. ctx.Err()
				// non-nil means we initiated the close ourselves
				// (e.g. ping goroutine cancelled) — skip the log
				// in that case to avoid duplicating the ping-fail
				// entry. websocket.StatusNormalClosure,
				// StatusGoingAway, and StatusNoStatusRcvd are the
				// normal close shapes browsers emit on tab navigation
				// / shutdown — log them at Debug so noisy environments
				// stay readable.
				// Everything else (read timeouts, frame errors,
				// peer-side resets) is Info so the abnormal
				// disconnects show up in production logs.
				if ctx.Err() == nil {
					switch websocket.CloseStatus(err) {
					case websocket.StatusNormalClosure, websocket.StatusGoingAway, websocket.StatusNoStatusRcvd:
						s.logger.Debug("agent websocket closed by client",
							"agent", agentID, "err", err)
					default:
						// EOF-family errors without a close frame are the
						// norm for mobile browsers that drop the TCP
						// connection on navigate / background. Not actionable.
						if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
							s.logger.Debug("agent websocket closed (EOF)",
								"agent", agentID, "err", err)
						} else {
							s.logger.Info("agent websocket read ended",
								"agent", agentID, "err", err)
						}
					}
				}
				return
			}

			var msg agentWSClientMsg
			if err := json.Unmarshal(data, &msg); err != nil {
				s.logger.Debug("invalid agent ws message", "err", err)
				continue
			}

			select {
			case clientMsgs <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Main loop: process client messages and stream events
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			_ = writeJSON(ctx, conn, agentHeartbeatMsg())
		case event, ok := <-bgEvents:
			if !ok {
				bgEvents = nil
				_ = writeJSON(ctx, conn, s.synthesizeTerminal(agentID))
				continue
			}
			_ = writeJSON(ctx, conn, event)
			if event.Type == "done" || event.Type == "error" {
				bgEvents = nil // terminal event, stop reading
			}
		case dm := <-directMsgs:
			if dm != nil {
				_ = writeJSON(ctx, conn, agent.ChatEvent{Type: "message", Message: dm})
			}
		case <-chatStarted:
			// A new chat was started (e.g. by cron or notification) while idle.
			if bgEvents != nil {
				continue // already streaming a chat
			}
			newBgEvents, newBgUnsub := s.resumeBackgroundChat(ctx, conn, agentID)
			if newBgEvents != nil {
				bgEvents = newBgEvents
				if bgUnsub != nil {
					bgUnsub()
				}
				bgUnsub = newBgUnsub
			}
		case msg := <-clientMsgs:
			switch msg.Type {
			case "message":
				if msg.Content == "" && len(msg.Attachments) == 0 {
					continue
				}

				// Validate attachments: paths must be inside uploadDir and exist on disk.
				selfPeerID := ""
				if s.peerID != nil {
					selfPeerID = s.peerID.DeviceID
				}
				validatedAtts := validateAttachmentsForPeer(msg.Attachments, selfPeerID)
				if len(validatedAtts) != len(msg.Attachments) {
					_ = writeJSON(ctx, conn, map[string]string{
						"type":         "error",
						"errorMessage": "an attachment belongs to a different holder or is no longer available; upload it again",
					})
					continue
				}

				// Reject empty messages after validation
				if msg.Content == "" && len(validatedAtts) == 0 {
					continue
				}

				// §3.7 per-frame fencing: the WS upgrade is a
				// GET so AgentFencingMiddleware lets it pass,
				// but every "message" frame here triggers a
				// Chat that writes to the agent's tables.
				// Re-check the lock holder so a handoff that
				// landed mid-conversation refuses follow-up
				// turns on this peer instead of silently
				// writing under the new holder's nose.
				if !s.fencingAllowsAgentWrite(ctx, agentID) {
					_ = writeJSON(ctx, conn, map[string]string{
						"type":         "error",
						"errorMessage": "agent_lock is held by another peer; reload to reconnect to the holder",
					})
					continue
				}

				// Check if agent is busy
				if s.agents.IsBusy(agentID) {
					_ = writeJSON(ctx, conn, map[string]string{
						"type":         "error",
						"errorMessage": "agent is busy",
					})
					continue
				}

				// Send "thinking" status
				_ = writeJSON(ctx, conn, map[string]string{
					"type":   "status",
					"status": "thinking",
				})

				// Use background context for chat so it survives WebSocket disconnects.
				// The response is saved to transcript even if the client navigates away.
				turnCtx, turnDone := agent.WithChatCompletion(context.Background())
				releaseRelay := func() {}
				hubPeerID, _, hubErr := s.externalChatHubAddress(turnCtx, r, "")
				if hubErr == nil {
					if s.externalChatRelays != nil {
						releaseRelay = s.externalChatRelays.acquire(agentID, hubPeerID)
					}
				} else if auth.FromContext(r.Context()).IsPeer() {
					_ = writeJSON(ctx, conn, map[string]string{
						"type":         "error",
						"errorMessage": "the remote holder could not authenticate its Hub: " + hubErr.Error(),
					})
					continue
				}
				chatCtx := restartSendCtx(turnCtx, r, msg.AllowDuringRestart)
				events, err := s.agents.Chat(chatCtx, agentID, msg.Content, "user", validatedAtts)
				if err != nil {
					releaseRelay()
					errPayload := map[string]string{
						"type":         "error",
						"errorMessage": err.Error(),
					}
					if s.isConfirmableRestartErr(err) {
						errPayload["errorCode"] = "server_restarting"
						errPayload["errorMessage"] = "server is restarting"
					}
					_ = writeJSON(ctx, conn, errPayload)
					continue
				}
				// Chat intentionally survives a WebSocket disconnect. Keep the
				// holder-file callback authorized until the actual backend turn,
				// not merely this browser subscription, reaches a terminal event.
				go func() {
					<-turnDone
					releaseRelay()
				}()

				// Stream events to client, while also listening for abort
				s.streamAgentEvents(ctx, conn, events, agentID, clientMsgs, directMsgs, heartbeat)

			case "steer":
				if msg.Content == "" {
					continue
				}
				// Same §3.7 per-frame fencing as "message": a steer
				// writes to the running turn's stdin and appends to
				// the transcript, so a stale holder must be refused
				// after a handoff.
				if !s.fencingAllowsAgentWrite(ctx, agentID) {
					_ = writeJSON(ctx, conn, map[string]string{
						"type":         "error",
						"errorMessage": "agent_lock is held by another peer; reload to reconnect to the holder",
					})
					continue
				}
				steerCtx := restartSendCtxFromContext(ctx, ctx, msg.AllowDuringRestart)
				if _, err := s.agents.Steer(steerCtx, agentID, msg.Content); err != nil {
					errPayload := map[string]string{
						"type":         "error",
						"errorMessage": err.Error(),
					}
					if s.isConfirmableRestartErr(err) {
						errPayload["errorCode"] = "server_restarting"
						errPayload["errorMessage"] = "server is restarting"
					}
					_ = writeJSON(ctx, conn, errPayload)
				}

			case "abort":
				s.agents.AbortByUser(agentID)
				if err := s.stopMainGoalHandoff(ctx, agentID); err != nil {
					_ = writeJSON(ctx, conn, map[string]string{"type": "error", "errorMessage": "Goal handoff stop could not be confirmed: " + err.Error()})
				}
				if bgEvents != nil {
					terminal := drainAfterAbort(ctx, bgEvents)
					bgEvents = nil
					if bgUnsub != nil {
						bgUnsub()
						bgUnsub = nil
					}
					if terminal != nil {
						_ = writeJSON(ctx, conn, *terminal)
					} else {
						_ = writeJSON(ctx, conn, agent.ChatEvent{Type: "done"})
					}
				}
			}
		}
	}
}

// streamAgentEvents streams chat events to the WebSocket while allowing
// abort messages to be processed concurrently.
func (s *Server) streamAgentEvents(
	ctx context.Context,
	conn *websocket.Conn,
	events <-chan agent.ChatEvent,
	agentID string,
	clientMsgs <-chan agentWSClientMsg,
	directMsgs <-chan *agent.Message,
	heartbeat *time.Ticker,
) {
	for {
		select {
		case <-ctx.Done():
			// WebSocket disconnected — let chat continue in background.
			// Don't abort: the response will be saved to transcript.
			// Drain remaining events so the broadcaster's per-sub forwarder
			// goroutine doesn't block on the unread channel.
			drainEventsAsync(events)
			return
		case <-heartbeat.C:
			// Keep the heartbeat flowing during a turn that produces no
			// events for a while (e.g. a long silent tool call), so the
			// client watchdog doesn't force-reconnect mid-turn.
			if err := writeJSON(ctx, conn, agentHeartbeatMsg()); err != nil {
				drainEventsAsync(events)
				return
			}
		case dm := <-directMsgs:
			if dm != nil {
				if err := writeJSON(ctx, conn, agent.ChatEvent{Type: "message", Message: dm}); err != nil {
					drainEventsAsync(events)
					return
				}
			}
		case event, ok := <-events:
			if !ok {
				_ = writeJSON(ctx, conn, s.synthesizeTerminal(agentID))
				return
			}
			if err := writeJSON(ctx, conn, event); err != nil {
				// Write failed (WS disconnected) — let chat continue.
				drainEventsAsync(events)
				return
			}
			if event.Type == "done" || event.Type == "error" {
				// Broadcaster already closed the sub after the terminal push;
				// the forwarder will close the channel — no drain needed.
				return
			}
		case msg := <-clientMsgs:
			switch msg.Type {
			case "abort":
				s.agents.AbortByUser(agentID)
				if err := s.stopMainGoalHandoff(ctx, agentID); err != nil {
					_ = writeJSON(ctx, conn, map[string]string{"type": "error", "errorMessage": "Goal handoff stop could not be confirmed: " + err.Error()})
				}
				terminal := drainAfterAbort(ctx, events)
				if terminal != nil {
					_ = writeJSON(ctx, conn, *terminal)
				} else {
					_ = writeJSON(ctx, conn, agent.ChatEvent{Type: "done"})
					// drainAfterAbort timed out — keep draining in background
					// so the forwarder eventually exits.
					drainEventsAsync(events)
				}
				return
			case "steer":
				if msg.Content == "" {
					continue
				}
				// Same §3.7 per-frame fencing as "message": a steer
				// writes to the running turn's stdin and appends to
				// the transcript, so a stale holder must be refused
				// after a handoff.
				if !s.fencingAllowsAgentWrite(ctx, agentID) {
					_ = writeJSON(ctx, conn, map[string]string{
						"type":         "error",
						"errorMessage": "agent_lock is held by another peer; reload to reconnect to the holder",
					})
					continue
				}
				steerCtx := restartSendCtxFromContext(ctx, ctx, msg.AllowDuringRestart)
				if _, err := s.agents.Steer(steerCtx, agentID, msg.Content); err != nil {
					errPayload := map[string]string{
						"type":         "error",
						"errorMessage": err.Error(),
					}
					if s.isConfirmableRestartErr(err) {
						errPayload["errorCode"] = "server_restarting"
						errPayload["errorMessage"] = "server is restarting"
					}
					_ = writeJSON(ctx, conn, errPayload)
				}
			}
			// Ignore other messages while streaming
		}
	}
}

// drainEventsAsync consumes the remainder of an agent event channel in a
// goroutine. Use it before returning from a streaming loop when the chat may
// still be producing events — otherwise the per-subscriber forwarder
// goroutine in chatBroadcaster will block on the unread channel and leak.
func drainEventsAsync(events <-chan agent.ChatEvent) {
	go func() {
		for range events {
		}
	}()
}

// synthesizeTerminal creates a terminal event from the transcript when the
// broadcaster's channel closed without delivering one. It searches recent
// messages for the latest assistant message (skipping trailing system error
// messages that may have been appended after the response). If no assistant
// message is found, it falls back to the most recent persisted system error.
func (s *Server) synthesizeTerminal(agentID string) agent.ChatEvent {
	msgs, _ := s.agents.Messages(agentID, 5)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return agent.ChatEvent{Type: "done", Message: msgs[i]}
		}
	}
	// No assistant message found — look for a persisted system error
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "system" && strings.HasPrefix(msgs[i].Content, agent.NoticeErrorPrefix) {
			errText := strings.TrimPrefix(msgs[i].Content, agent.NoticeErrorPrefix)
			return agent.ChatEvent{Type: "error", ErrorMessage: errText}
		}
	}
	return agent.ChatEvent{Type: "error", ErrorMessage: "chat ended unexpectedly"}
}

// validateAttachments checks that each attachment path is inside the upload
// directory and exists on disk, then rebuilds metadata from the file system.
// Any attachment that fails validation is silently dropped.
func validateAttachments(atts []agent.MessageAttachment) []agent.MessageAttachment {
	return validateAttachmentsForPeer(atts, "")
}

func validateAttachmentsForPeer(atts []agent.MessageAttachment, selfPeerID string) []agent.MessageAttachment {
	if len(atts) == 0 {
		return nil
	}

	// Resolve uploadDir once (handles /tmp → /private/tmp on macOS)
	canonicalUploadDir, err := filepath.EvalSymlinks(uploadDir)
	if err != nil {
		canonicalUploadDir = uploadDir
	}

	result := make([]agent.MessageAttachment, 0, len(atts))
	for _, a := range atts {
		if a.PeerID != "" && selfPeerID != "" && a.PeerID != selfPeerID {
			continue
		}
		// Resolve to absolute, canonical path
		resolved, err := filepath.Abs(a.Path)
		if err != nil {
			continue
		}
		resolved, err = filepath.EvalSymlinks(resolved)
		if err != nil {
			continue
		}

		// Must be inside the upload directory
		if !strings.HasPrefix(resolved, canonicalUploadDir+string(filepath.Separator)) && resolved != canonicalUploadDir {
			continue
		}

		// Must exist
		info, err := os.Stat(resolved)
		if err != nil || info.IsDir() {
			continue
		}

		// Derive metadata from disk, not client. Strip control characters
		// from filenames to prevent prompt injection via crafted names.
		name := uploadpath.SanitizeName(resolved)
		mimeType := mime.TypeByExtension(filepath.Ext(name))
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		result = append(result, agent.MessageAttachment{
			Path:   resolved,
			Name:   name,
			Size:   info.Size(),
			Mime:   mimeType,
			PeerID: a.PeerID,
		})
	}
	return result
}

// resumeBackgroundChat checks for an active chat and sets up live event
// streaming if one is running. Returns the event channel and unsubscribe func.
func (s *Server) resumeBackgroundChat(
	ctx context.Context,
	conn *websocket.Conn,
	agentID string,
) (<-chan agent.ChatEvent, func()) {
	since, past, live, unsub, busy := s.agents.Subscribe(agentID)
	if !busy {
		return nil, nil
	}

	_ = writeJSON(ctx, conn, map[string]any{
		"type":      "status",
		"status":    "thinking",
		"startedAt": since.Format(time.RFC3339),
	})

	// Replay past events so the client catches up.
	sentTerminal := false
	for _, ev := range past {
		_ = writeJSON(ctx, conn, ev)
		if ev.Type == "done" || ev.Type == "error" {
			sentTerminal = true
			break
		}
	}

	if sentTerminal {
		unsub()
		return nil, nil
	}
	if live != nil {
		return live, unsub
	}

	// Fallback: no broadcaster available, poll for completion.
	unsub()
	ch := make(chan agent.ChatEvent, 1)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !s.agents.IsBusy(agentID) {
					ev := s.synthesizeTerminal(agentID)
					select {
					case ch <- ev:
					case <-ctx.Done():
					}
					return
				}
			}
		}
	}()
	return ch, nil
}

// drainAfterAbort reads from an event channel after abort, waiting up to 10s
// for a terminal event. Returns the terminal event if one was received.
func drainAfterAbort(ctx context.Context, events <-chan agent.ChatEvent) *agent.ChatEvent {
	drainTimer := time.NewTimer(10 * time.Second)
	defer drainTimer.Stop()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if ev.Type == "done" || ev.Type == "error" {
				return &ev
			}
		case <-drainTimer.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}
