package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

func postTTSSynthesize(t *testing.T, srv *Server, agentID, body string, p auth.Principal) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/tts/synthesize?raw=1", bytes.NewBufferString(body))
	r.SetPathValue("id", agentID)
	r = authedRequest(r, p)
	rr := httptest.NewRecorder()
	srv.handleTTSSynthesize(rr, r)
	return rr
}

// TestTTSSynthesize_SelfWithTTSDisabled: the fixture agents have no TTS
// config. The agent itself (kojo-tts-speak) must get past the old
// tts_disabled gate; with no Gemini key anywhere the call then fails
// upstream instead of with 403.
func TestTTSSynthesize_SelfWithTTSDisabled(t *testing.T) {
	for _, env := range []string{"KOJO_GEMINI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY"} {
		t.Setenv(env, "")
	}
	srv, self, _, _ := newAttentionTestServer(t)
	rr := postTTSSynthesize(t, srv, self, `{"text":"<sigh> テスト","format":"wav"}`, auth.Principal{Role: auth.RoleAgent, AgentID: self})
	if rr.Code == http.StatusForbidden {
		t.Fatalf("self synthesis refused: %d %s", rr.Code, rr.Body.String())
	}
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "tts_failed") {
		t.Errorf("status = %d body = %s, want 502 tts_failed without a key", rr.Code, rr.Body.String())
	}
}

func TestTTSSynthesize_OtherAgentForbidden(t *testing.T) {
	srv, self, other, _ := newAttentionTestServer(t)
	rr := postTTSSynthesize(t, srv, other, `{"text":"x"}`, auth.Principal{Role: auth.RoleAgent, AgentID: self})
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rr.Code)
	}
}

func TestTTSSynthesize_RejectsBadOverrides(t *testing.T) {
	srv, self, _, _ := newAttentionTestServer(t)
	p := auth.Principal{Role: auth.RoleAgent, AgentID: self}
	for name, body := range map[string]string{
		"bad voice":      `{"text":"x","voice":"bad voice!"}`,
		"long style":     `{"text":"x","stylePrompt":"` + strings.Repeat("あ", 501) + `"}`,
		"empty text":     `{"text":"  "}`,
		"invalid format": `{"text":"x","format":"flac"}`,
	} {
		rr := postTTSSynthesize(t, srv, self, body, p)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d body = %s, want 400", name, rr.Code, rr.Body.String())
		}
	}
}

func TestTTSPreview_CustomTextValidationAndAuth(t *testing.T) {
	srv, self, _, _ := newAttentionTestServer(t)
	owner := auth.Principal{Role: auth.RoleOwner}
	agentP := auth.Principal{Role: auth.RoleAgent, AgentID: self}

	// Non-owner forbidden
	r := authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/tts/preview", bytes.NewBufferString(`{"voice":"Kore","text":"こんにちは"}`)), agentP)
	rr := httptest.NewRecorder()
	srv.handleTTSPreview(rr, r)
	if rr.Code != http.StatusForbidden {
		t.Errorf("agent preview status = %d, want 403", rr.Code)
	}

	// Over 800 runes rejected with 400
	longText := `{"voice":"Kore","text":"` + strings.Repeat("あ", 801) + `"}`
	r = authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/tts/preview", bytes.NewBufferString(longText)), owner)
	rr = httptest.NewRecorder()
	srv.handleTTSPreview(rr, r)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("long preview text status = %d body = %s, want 400", rr.Code, rr.Body.String())
	}

	// Over 500 runes stylePrompt rejected with 400
	longStyle := `{"voice":"Kore","stylePrompt":"` + strings.Repeat("あ", 501) + `"}`
	r = authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/tts/preview", bytes.NewBufferString(longStyle)), owner)
	rr = httptest.NewRecorder()
	srv.handleTTSPreview(rr, r)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("long preview style status = %d body = %s, want 400", rr.Code, rr.Body.String())
	}
}

func TestTTSVoices_OwnerOnlyAndValidation(t *testing.T) {
	srv, self, _, _ := newAttentionTestServer(t)
	owner := auth.Principal{Role: auth.RoleOwner}
	agentP := auth.Principal{Role: auth.RoleAgent, AgentID: self}
	privP := auth.Principal{Role: auth.RolePrivAgent, AgentID: self}

	// Middleware AllowNonOwner must deny non-owner agents on all three routes
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/tts/voices"},
		{http.MethodPost, "/api/v1/tts/voices/design"},
		{http.MethodDelete, "/api/v1/tts/voices/voice_123"},
	} {
		if auth.AllowNonOwner(agentP, tc.method, tc.path) {
			t.Errorf("AllowNonOwner(agent) unexpectedly permitted %s %s", tc.method, tc.path)
		}
		if auth.AllowNonOwner(privP, tc.method, tc.path) {
			t.Errorf("AllowNonOwner(priv) unexpectedly permitted %s %s", tc.method, tc.path)
		}
	}

	// Direct handler owner-only checks
	for _, tc := range []struct {
		name string
		fn   http.HandlerFunc
		req  *http.Request
	}{
		{"list", srv.handleTTSVoicesList, httptest.NewRequest(http.MethodGet, "/api/v1/tts/voices", nil)},
		{"design", srv.handleTTSVoiceDesign, httptest.NewRequest(http.MethodPost, "/api/v1/tts/voices/design", bytes.NewBufferString(`{"displayName":"x","prompt":"y"}`))},
		{"delete", srv.handleTTSVoiceDelete, func() *http.Request {
			r := httptest.NewRequest(http.MethodDelete, "/api/v1/tts/voices/voice_1", nil)
			r.SetPathValue("voiceId", "voice_1")
			return r
		}()},
	} {
		rr := httptest.NewRecorder()
		tc.fn(rr, authedRequest(tc.req, agentP))
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s by agent: status = %d, want 403", tc.name, rr.Code)
		}
	}

	// Design validation
	for name, body := range map[string]string{
		"missing name":   `{"prompt":"calm"}`,
		"missing prompt": `{"displayName":"test"}`,
		"bad gender":     `{"displayName":"test","prompt":"calm","gender":"other"}`,
		"bad lang":       `{"displayName":"test","prompt":"calm","languageCode":"bad lang!"}`,
		"bad baseVoice":  `{"displayName":"test","prompt":"calm","baseVoice":"bad voice!"}`,
		"bad model":      `{"displayName":"test","prompt":"calm","model":"unknown-model"}`,
	} {
		r := authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/tts/voices/design", bytes.NewBufferString(body)), owner)
		rr := httptest.NewRecorder()
		srv.handleTTSVoiceDesign(rr, r)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("design %s: status = %d body = %s, want 400", name, rr.Code, rr.Body.String())
		}
	}

	// List query validation
	for name, query := range map[string]string{
		"bad type":      "?type=unknown",
		"bad gender":    "?gender=unknown",
		"bad pitch":     "?pitch=ultra",
		"bad lang":      "?language_code=bad%20lang",
		"bad page_size": "?page_size=999",
		"zero page":     "?page_size=0",
	} {
		r := authedRequest(httptest.NewRequest(http.MethodGet, "/api/v1/tts/voices"+query, nil), owner)
		rr := httptest.NewRecorder()
		srv.handleTTSVoicesList(rr, r)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("list %s: status = %d body = %s, want 400", name, rr.Code, rr.Body.String())
		}
	}

	// Delete voiceId validation
	for _, bad := range []string{"", "..", "voice_..1", "bad voice!"} {
		r := httptest.NewRequest(http.MethodDelete, "/api/v1/tts/voices/x", nil)
		r.SetPathValue("voiceId", bad)
		rr := httptest.NewRecorder()
		srv.handleTTSVoiceDelete(rr, authedRequest(r, owner))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("delete %q: status = %d body = %s, want 400", bad, rr.Code, rr.Body.String())
		}
	}

	// Refuse deleting a voice still assigned to a saved agent
	if _, err := srv.agents.Update(self, agent.AgentUpdateConfig{
		TTS: &agent.TTSConfig{Enabled: true, Voice: "voice_inuse1"},
	}); err != nil {
		t.Fatalf("assign tts voice: %v", err)
	}
	r := httptest.NewRequest(http.MethodDelete, "/api/v1/tts/voices/voice_inuse1", nil)
	r.SetPathValue("voiceId", "voice_inuse1")
	rr := httptest.NewRecorder()
	srv.handleTTSVoiceDelete(rr, authedRequest(r, owner))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "voice_in_use") {
		t.Errorf("delete in-use voice: status = %d body = %s, want 409 voice_in_use", rr.Code, rr.Body.String())
	}
}
