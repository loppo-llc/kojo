package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/coder/websocket"
	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/peer"
	"github.com/loppo-llc/kojo/internal/store"
)

// docs/multi-device-storage.md §3.7 — cross-peer UI WebSocket
// proxy.
//
// The UI lives on Hub. The user connects to Hub's
// /api/v1/agents/{id}/ws which historically just spawned the
// chat loop locally. After the §3.7 device switch this can land
// on a host that is no longer the agent's home_peer — the agent
// runtime is on the target peer and only THAT peer's PTY can
// service chat events.
//
// The proxy:
//   1. Reads agent_locks.holder_peer.
//   2. If holder == local peer → fall through to the local
//      handler (existing handleAgentWebSocket behaviour).
//   3. Otherwise → upgrade the UI's WS on this side, dial the
//      target peer's /api/v1/agents/{id}/ws over tsnet (target's
//      ServeAuthTsnet stamps RolePeer from the WhoIs-resolved
//      peer_registry row), and pipe binary frames both ways
//      until either side closes.
//
// This keeps the UI bookmark stable: the user always points at
// Hub. When an agent moves to target, chat IO transparently
// flows through Hub to target's PTY.

// handleAgentWebSocketRouting is the top-level dispatcher. If
// agent_locks says the agent's holder is the local peer, defer
// to handleAgentWebSocket; otherwise proxy. Returns true when the
// router itself wrote a 4xx/5xx (so the caller knows the request
// is done); false means "delegate to local handler".
func (s *Server) handleAgentWebSocketRouting(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "missing agent id")
		return
	}
	// No peer identity wired (test fixture / single-host build):
	// always local.
	if s.peerID == nil || s.agents == nil || s.agents.Store() == nil {
		s.handleAgentWebSocket(w, r)
		return
	}
	lock, err := s.agents.Store().GetAgentLock(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// No lock claimed yet. The local handler will
			// trigger AgentLockGuard.AddAgent → Acquire on
			// the first write; serve locally for now.
			s.handleAgentWebSocket(w, r)
			return
		}
		s.logger.Error("agent ws router: lock read failed",
			"agent", agentID, "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable",
			"agent lock read failed")
		return
	}
	if lock.HolderPeer == "" || lock.HolderPeer == s.peerID.DeviceID {
		if p := auth.FromContext(r.Context()); p.IsPeer() &&
			(lock.AllowedProxyPeer == "" || lock.AllowedProxyPeer != p.PeerID) {
			writeError(w, http.StatusForbidden, "forbidden",
				"peer is not the agent's allowed proxy")
			return
		}
		s.handleAgentWebSocket(w, r)
		return
	}
	// RolePeer callers are TERMINAL — a request from another
	// peer's WS proxy MUST land on this peer's own handler if
	// we hold the lock; otherwise refuse with 409 wrong_holder
	// rather than re-proxy. Without this guard, a stale lock
	// view could cycle the WS upgrade between peers and create
	// an unbounded proxy chain.
	if p := auth.FromContext(r.Context()); p.IsPeer() {
		writeError(w, http.StatusConflict, "wrong_holder",
			"agent_lock holder is "+lock.HolderPeer+", not this peer; orchestrator must dial the holder directly")
		return
	}
	// Owner / agent caller — proxy to the holder peer.
	s.proxyAgentWebSocket(w, r, agentID, lock.HolderPeer)
}

// proxyAgentWebSocket dials targetPeer's /api/v1/agents/{id}/ws
// with peer-auth headers, accepts the inbound UI WebSocket, and
// pumps frames both ways. Closes both sides when either reads an
// error.
func (s *Server) proxyAgentWebSocket(w http.ResponseWriter, r *http.Request, agentID, targetDeviceID string) {
	targetRec, err := s.agents.Store().GetPeer(r.Context(), targetDeviceID)
	if err != nil {
		s.logger.Error("agent ws proxy: target peer not in registry",
			"agent", agentID, "holder", targetDeviceID, "err", err)
		writeError(w, http.StatusBadGateway, "bad_gateway",
			"agent lock points at unknown peer "+targetDeviceID)
		return
	}
	addr, err := peer.NormalizeAddress(targetRec.URL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "bad_gateway",
			"target peer has no usable dial address: "+err.Error())
		return
	}

	// forwardWebSocketToPeer dials the target FIRST (so a target-side
	// reject surfaces as a clean HTTP error before the inbound conn is
	// upgraded), authenticates by Tailnet identity (no Authorization
	// header), and disables keep-alives per hop. See its doc comment.
	s.forwardWebSocketToPeer(w, r, peerWSForward{
		addr:           addr,
		path:           "/api/v1/agents/" + agentID + "/ws",
		buildErrPrefix: "build upgrade request: ",
		dialErrPrefix:  "connect to holder peer: ",
		onDialErr: func(err error) {
			s.logger.Warn("agent ws proxy: dial target failed",
				"agent", agentID, "target", targetDeviceID, "err", err)
		},
		onAcceptErr: func(err error) {
			s.logger.Error("agent ws proxy: accept inbound failed",
				"agent", agentID, "err", err)
		},
		mapFirst: s.localizeConnected,
		onClosed: func() {
			s.logger.Debug("agent ws proxy: closed",
				"agent", agentID, "target", targetDeviceID)
		},
	})
}

// localizeConnected replaces a holder's "connected" handshake with this
// server's own. The UI compares that version with its bundle's to decide
// whether to offer a reload, and the bundle comes from this server: the
// holder's version would raise a prompt no reload could clear.
func (s *Server) localizeConnected(data []byte) []byte {
	var msg struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &msg) != nil || msg.Type != "connected" {
		return data
	}
	out, err := json.Marshal(agentConnectedMsg(s.version))
	if err != nil {
		return data
	}
	return out
}

// fencingAllowsAgentWrite returns true when the local peer is
// still the lock holder for the agent. Mirrors the request-level
// gate in auth.AgentFencingMiddleware but checks per chat-frame —
// the WS upgrade is a GET (read), the frames are writes.
//
// Fail-closed: a transient lock read error returns false so an
// unknown-holder write doesn't slip past the gate (the
// middleware itself returns 503 on lock-read failure; the WS
// surface returns false here and the caller surfaces an "agent
// busy elsewhere" error frame which the user can react to by
// reloading the page). A missing lock row (ErrNotFound) passes
// because no one has claimed the agent yet — same semantic as
// the request-level middleware.
func (s *Server) fencingAllowsAgentWrite(ctx context.Context, agentID string) bool {
	if s.peerID == nil || s.agents == nil || s.agents.Store() == nil {
		return true
	}
	lock, err := s.agents.Store().GetAgentLock(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true
		}
		s.logger.Warn("agent ws: fencing check failed; refusing frame",
			"agent", agentID, "err", err)
		return false
	}
	return lock.HolderPeer == "" || lock.HolderPeer == s.peerID.DeviceID
}

// copyWS forwards frames src → dst until either side returns an
// error. Preserves the original frame type (binary vs text) so
// JSON frames the local handler emits round-trip identically.
// mapFirst, if non-nil, rewrites the first frame.
func copyWS(ctx context.Context, src, dst *websocket.Conn, mapFirst func([]byte) []byte) {
	for {
		typ, data, err := src.Read(ctx)
		if err != nil {
			_ = dst.Close(websocket.StatusNormalClosure, "peer closed")
			return
		}
		if mapFirst != nil {
			data = mapFirst(data)
			mapFirst = nil
		}
		if err := dst.Write(ctx, typ, data); err != nil {
			_ = src.Close(websocket.StatusNormalClosure, "peer closed")
			return
		}
	}
}
