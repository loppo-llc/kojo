package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/muselink"
)

const musePairTTL = 10 * time.Minute

type musePairEntry struct {
	mu         sync.Mutex
	id         string
	externalID string
	expiresAt  time.Time
	session    *muselink.AuthSession
}

type musePairResponse struct {
	PairID            string                     `json:"pairId,omitempty"`
	NodeID            string                     `json:"nodeId,omitempty"`
	Stage             muselink.AuthStage         `json:"stage"`
	PasswordAvailable bool                       `json:"passwordAvailable,omitempty"`
	OTPAvailable      bool                       `json:"otpAvailable,omitempty"`
	Methods           []muselink.TwoFactorMethod `json:"methods,omitempty"`
	SelectedMethod    string                     `json:"selectedMethod,omitempty"`
	ExpiresAt         int64                      `json:"expiresAt,omitempty"`
	Issue             *muselink.AuthIssue        `json:"issue,omitempty"`
	Agent             *externalAgentView         `json:"agent,omitempty"`
}

func (p *externalPusher) putMusePairSession(externalID string, sess *muselink.AuthSession) *musePairEntry {
	now := p.now()
	entry := &musePairEntry{
		id:         newExternalPushDeliveryID(),
		externalID: externalID,
		expiresAt:  now.Add(musePairTTL),
		session:    sess,
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, existing := range p.musePairSessions {
		if existing.externalID == externalID || !now.Before(existing.expiresAt) {
			delete(p.musePairSessions, k)
		}
	}
	p.musePairSessions[entry.id] = entry
	return entry
}

func (p *externalPusher) getMusePairSession(pairID, externalID string) *musePairEntry {
	if pairID == "" {
		return nil
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.musePairSessions[pairID]
	if entry == nil || entry.externalID != externalID {
		return nil
	}
	if !now.Before(entry.expiresAt) {
		delete(p.musePairSessions, pairID)
		return nil
	}
	return entry
}

func (p *externalPusher) deleteMusePairSession(pairID, externalID string) {
	if pairID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.musePairSessions[pairID]; entry != nil && entry.externalID == externalID {
		delete(p.musePairSessions, pairID)
	}
}

func musePairViewFromEntry(entry *musePairEntry, issue *muselink.AuthIssue) musePairResponse {
	sess := entry.session
	var methods []muselink.TwoFactorMethod
	if len(sess.Methods) > 0 {
		methods = append([]muselink.TwoFactorMethod(nil), sess.Methods...)
	}
	if issue == nil && sess.Error != nil {
		cp := *sess.Error
		issue = &cp
	}
	return musePairResponse{
		PairID:            entry.id,
		NodeID:            sess.NodeID,
		Stage:             sess.Stage,
		PasswordAvailable: sess.PasswordAvailable,
		OTPAvailable:      sess.OTPAvailable,
		Methods:           methods,
		SelectedMethod:    sess.SelectedMethod,
		ExpiresAt:         entry.expiresAt.UnixMilli(),
		Issue:             issue,
	}
}

func (s *Server) handleStartMusePair(w http.ResponseWriter, r *http.Request) {
	_, rec, ok := s.externalByPath(w, r)
	if !ok {
		return
	}
	creds := s.externalPushCreds()
	if creds == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "credential store unavailable")
		return
	}
	var req struct {
		SDKToken string `json:"sdkToken"`
		NodeID   string `json:"nodeId"`
		Contact  string `json:"contact"`
		Region   string `json:"region"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}

	sdkTok := strings.TrimSpace(req.SDKToken)
	if sdkTok == "" {
		saved, hasSaved, err := s.getExternalPushSecret(rec.ID, externalPushMuseSDKSecret)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if !hasSaved {
			writeError(w, http.StatusBadRequest, "invalid_request", "museSdkToken is required")
			return
		}
		sdkTok = saved
	}
	if !muselink.ValidateSDKToken(sdkTok) {
		writeError(w, http.StatusBadRequest, "invalid_request", "museSdkToken format is invalid (expected mgst_...)")
		return
	}

	nodeID := strings.TrimSpace(req.NodeID)
	if nodeID == "" {
		var err error
		nodeID, err = muselink.GenerateNodeID("kojo")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
	} else if !muselink.ValidateNodeID(nodeID) {
		writeError(w, http.StatusBadRequest, "invalid_request", "museNodeId must match <prefix>-<6 hex chars>")
		return
	}

	contact := strings.TrimSpace(req.Contact)
	if contact == "" || len(contact) > 256 {
		writeError(w, http.StatusBadRequest, "invalid_request", "contact (email or phone) is required")
		return
	}
	region := strings.TrimSpace(req.Region)
	if region != "" && !isASCIIAlpha2(region) {
		writeError(w, http.StatusBadRequest, "invalid_request", "region must be a 2-letter country code")
		return
	}

	sess, err := muselink.NewAuthSession(nodeID, sdkTok)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := s.external.pusher.museClient.BeginWebLogin(r.Context(), sess, contact, region); err != nil {
		issue := muselink.ClassifyAuthError(err)
		writeJSONResponse(w, http.StatusOK, musePairResponse{
			NodeID: nodeID,
			Stage:  muselink.AuthStageContact,
			Issue:  &issue,
		})
		return
	}

	entry := s.external.pusher.putMusePairSession(rec.ID, sess)
	writeJSONResponse(w, http.StatusOK, musePairViewFromEntry(entry, nil))
}

func (s *Server) handleStepMusePair(w http.ResponseWriter, r *http.Request) {
	st, rec, ok := s.externalByPath(w, r)
	if !ok {
		return
	}
	creds := s.externalPushCreds()
	if creds == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "credential store unavailable")
		return
	}
	var req struct {
		PairID    string `json:"pairId"`
		Action    string `json:"action"`
		Value     string `json:"value"`
		SessionID string `json:"sessionId"`
		VMID      string `json:"vmId"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	pairID := strings.TrimSpace(req.PairID)
	entry := s.external.pusher.getMusePairSession(pairID, rec.ID)
	if entry == nil {
		writeError(w, http.StatusGone, "session_expired", "pairing session expired or not found")
		return
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !s.external.pusher.now().Before(entry.expiresAt) {
		s.external.pusher.deleteMusePairSession(pairID, rec.ID)
		writeError(w, http.StatusGone, "session_expired", "pairing session expired")
		return
	}

	dev, err := s.external.pusher.museClient.AdvanceWebLogin(r.Context(), entry.session, strings.TrimSpace(req.Action), req.Value)
	if err != nil {
		issue := muselink.ClassifyAuthError(err)
		writeJSONResponse(w, http.StatusOK, musePairViewFromEntry(entry, &issue))
		return
	}
	if dev == nil {
		resp := musePairViewFromEntry(entry, nil)
		if entry.session.Stage == muselink.AuthStageError {
			s.external.pusher.deleteMusePairSession(pairID, rec.ID)
			resp.PairID = ""
		}
		writeJSONResponse(w, http.StatusOK, resp)
		return
	}

	// Pairing succeeded: persist minted credentials encrypted under per-agent lock.
	mu := s.external.pusher.museLockFor(rec.ID)
	mu.Lock()
	saveErr := creds.SetToken(externalPushSecretProvider, "", rec.ID, externalPushMuseSDKSecret, dev.SDKToken, time.Time{})
	if saveErr == nil {
		saveErr = creds.SetToken(externalPushSecretProvider, "", rec.ID, externalPushMuseRefreshSecret, dev.RefreshToken, time.Time{})
	}
	if saveErr == nil && dev.AccessToken != "" {
		if b, mErr := json.Marshal(museAccessCache{Token: dev.AccessToken, SavedAt: dev.AccessSavedAt}); mErr == nil {
			saveErr = creds.SetToken(externalPushSecretProvider, "", rec.ID, externalPushMuseAccessSecret, string(b), time.Time{})
		}
	}
	mu.Unlock()
	if saveErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", saveErr.Error())
		return
	}

	prev, hasPrev := parseExternalPushConfig(rec.PushConfigJSON)
	cfg := externalPushConfig{
		Enabled:           false,
		Kind:              externalPushKindMuseLink,
		OnlyWhenOffline:   true,
		OnlyWhenMentioned: false,
		DebounceSec:       externalPushDefaultDebounceSec,
		MinIntervalSec:    externalPushDefaultMinIntervalSec,
		MaxPerHour:        externalPushDefaultMaxPerHour,
	}
	if hasPrev {
		cfg = prev
		cfg.Kind = externalPushKindMuseLink
	}
	cfg.MuseNodeID = dev.NodeID
	if rawSess := strings.TrimSpace(req.SessionID); rawSess != "" {
		if norm := muselink.NormalizeSessionID(rawSess); muselink.ValidateSessionID(norm) {
			cfg.MuseSessionID = norm
		}
	}
	if rawVM := strings.TrimSpace(req.VMID); rawVM != "" && len(rawVM) <= 128 && !strings.ContainsAny(rawVM, "\r\n\t ") {
		cfg.MuseVMID = rawVM
	}
	// Auto-enable when side chat ID is already known and there was no prior disabled config.
	if cfg.MuseSessionID != "" && !hasPrev {
		cfg.Enabled = true
	} else if cfg.MuseSessionID == "" {
		cfg.Enabled = false
	}

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out, err := st.SetExternalPushConfig(r.Context(), rec.ID, string(cfgBytes))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	s.external.pusher.deleteMusePairSession(pairID, rec.ID)
	s.onExternalAgentChanged(out.ID)
	if !cfg.Enabled {
		s.external.pusher.cancel(out.ID)
	}
	view := s.externalView(out)
	writeJSONResponse(w, http.StatusOK, musePairResponse{
		NodeID: dev.NodeID,
		Stage:  muselink.AuthStageDone,
		Agent:  &view,
	})
}

func (s *Server) handleCancelMusePair(w http.ResponseWriter, r *http.Request) {
	_, rec, ok := s.externalByPath(w, r)
	if !ok {
		return
	}
	s.external.pusher.deleteMusePairSession(strings.TrimSpace(r.PathValue("pairId")), rec.ID)
	w.WriteHeader(http.StatusNoContent)
}

func isASCIIAlpha2(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := 0; i < 2; i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}
